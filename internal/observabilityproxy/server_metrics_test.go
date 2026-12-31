/*
Copyright 2026 The Cozystack Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package observabilityproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	authorizationv1 "k8s.io/api/authorization/v1"
)

const metricsRoot = "/apis/cozystack.io/v1alpha1/namespaces/tenant-a/metrics/"

func promUpstream(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
}

func TestServerMetricsRebuildsUpstreamRequest(t *testing.T) {
	h := newHarness(t, Config{}, promUpstream)
	hostile := url.Values{
		"query":           {"sum(rate(container_cpu_usage_seconds_total[5m]))"},
		"start":           {unix(testNow.Add(-time.Hour))},
		"end":             {unix(testNow)},
		"step":            {"60"},
		"extra_filters":   {`{namespace=~".+"}`},
		"extra_filters[]": {`{namespace="tenant-b"}`, `{namespace=~".*"}`},
		"extra_label":     {"namespace=tenant-b"},
		"nocache":         {"1"},
	}
	headers := map[string]string{"AccountID": "9", "X-Forwarded-For": "1.2.3.4", "Cookie": "kc-access=secret"}

	resp := h.do(http.MethodGet, metricsRoot+"api/v1/query_range?"+hostile.Encode(), "good", nil, headers)
	_ = resp.Body.Close()
	resp = h.do(http.MethodPost, metricsRoot+"api/v1/query_range?extra_filters[]="+url.QueryEscape(`{namespace="x"}`), "good", hostile, headers)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("POST answered %d %s %q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}

	reqs := h.requests()
	if len(reqs) != 2 {
		t.Fatalf("upstream saw %d requests", len(reqs))
	}
	if reqs[0].form.Encode() != reqs[1].form.Encode() {
		t.Fatalf("GET and POST built different upstream requests:\n%v\n%v", reqs[0].form, reqs[1].form)
	}
	if n := h.kube.sars.Load(); n != 1 {
		t.Fatalf("SubjectAccessReviews = %d, want 1: POST must reuse the GET decision", n)
	}
	want := authorizationv1.ResourceAttributes{Verb: "list", Group: "cozystack.io", Resource: "metrics", Namespace: "tenant-a"}
	if got := h.kube.lastSAR.Load().ResourceAttributes; *got != want {
		t.Fatalf("SubjectAccessReview = %+v, want %+v", *got, want)
	}
	for _, r := range reqs {
		if r.path != "/api/v1/query_range" {
			t.Errorf("upstream path = %s", r.path)
		}
		if got := r.form["extra_filters[]"]; !slices.Equal(got, wantMetricsScope) {
			t.Errorf("extra_filters[] = %q", got)
		}
		if r.form.Has("extra_filters") || r.form.Has("extra_label") || r.form.Has("nocache") {
			t.Errorf("client parameter forwarded: %v", r.form)
		}
		for _, k := range []string{"Authorization", "AccountID", "X-Forwarded-For", "Cookie"} {
			if r.headers.Get(k) != "" {
				t.Errorf("client header %s forwarded", k)
			}
		}
	}
}

func TestServerMetricsStoreByRange(t *testing.T) {
	h := newHarness(t, Config{}, promUpstream)
	for _, path := range []string{
		"api/v1/query?query=up",
		"api/v1/query_range?query=up&step=600&start=" + unix(testNow.Add(-7*24*time.Hour)) + "&end=" + unix(testNow),
		"api/v1/label/pod/values",
	} {
		if got := h.status(http.MethodGet, metricsRoot+path, "good"); got != http.StatusOK {
			t.Fatalf("%s answered %d", path, got)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if want := []string{"shortterm", "longterm", "shortterm"}; len(h.stores) != 3 || h.stores[0] != want[0] || h.stores[1] != want[1] || h.stores[2] != want[2] {
		t.Fatalf("stores = %v, want %v", h.stores, want)
	}
	if r := h.got[2]; r.path != "/api/v1/label/pod/values" || !slices.Equal(r.form["match[]"], wantMetricsScope) {
		t.Fatalf("label values upstream = %s %v", r.path, r.form)
	}
}

func TestServerMetricsStatusCodes(t *testing.T) {
	h := newHarness(t, Config{}, promUpstream)
	tooLong := "api/v1/query_range?query=up&step=3600&start=" + unix(testNow.Add(-31*24*time.Hour)) + "&end=" + unix(testNow)
	if got := h.status(http.MethodGet, metricsRoot+tooLong, "good"); got != http.StatusUnprocessableEntity {
		t.Errorf("range above the limit answered %d, want 422", got)
	}
	if got := h.status(http.MethodGet, metricsRoot+"api/v1/series", "good"); got != http.StatusBadRequest {
		t.Errorf("series without match[] answered %d, want 400", got)
	}
	if got := h.status(http.MethodPut, metricsRoot+"api/v1/query?query=up", "good"); got != http.StatusMethodNotAllowed {
		t.Errorf("PUT answered %d, want 405", got)
	}
	if n := len(h.requests()); n != 0 {
		t.Errorf("upstream saw %d requests for refused ones", n)
	}

	h2 := newHarness(t, Config{}, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"status":"error","errorType":"422"}`, http.StatusUnprocessableEntity)
	})
	if got := h2.status(http.MethodGet, metricsRoot+"api/v1/query?query=up", "good"); got != http.StatusUnprocessableEntity {
		t.Errorf("upstream 422 answered as %d", got)
	}
	h2.upstream.Close()
	if got := h2.status(http.MethodGet, metricsRoot+"api/v1/query?query=up", "good"); got != http.StatusBadGateway {
		t.Errorf("unreachable upstream answered %d, want 502", got)
	}

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	h3 := newHarness(t, Config{RequestTimeout: 50 * time.Millisecond}, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	if got := h3.status(http.MethodGet, metricsRoot+"api/v1/query?query=up", "good"); got != http.StatusGatewayTimeout {
		t.Errorf("slow upstream answered %d, want 504", got)
	}

	h4 := newHarness(t, Config{Limiter: LimiterConfig{RatePerUser: 0.001, RateBurst: 1}}, promUpstream)
	h4.status(http.MethodGet, metricsRoot+"api/v1/query?query=up", "good")
	limited := h4.do(http.MethodGet, metricsRoot+"api/v1/query?query=up", "good", nil, nil)
	_ = limited.Body.Close()
	if limited.StatusCode != http.StatusTooManyRequests || limited.Header.Get("Retry-After") != "1000" {
		t.Errorf("rate-limited request answered %d with Retry-After %q, want 429 with 1000",
			limited.StatusCode, limited.Header.Get("Retry-After"))
	}
}

func TestServerMetricsConcurrency(t *testing.T) {
	entered, release := make(chan struct{}, 3), make(chan struct{})
	h := newHarness(t, Config{Limiter: LimiterConfig{MaxConcurrentPerUser: 1}}, func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		promUpstream(w, nil)
	})
	// Registered after the harness so it runs before the servers close.
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	held := make(chan int, 2)
	hold := func(token string) {
		go func() { held <- h.status(http.MethodGet, metricsRoot+"api/v1/query?query=up", token) }()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatalf("request of %s did not reach the upstream", token)
		}
	}
	hold("good")
	refused := make(chan *http.Response, 1)
	go func() {
		resp := h.do(http.MethodPost, metricsRoot+"api/v1/query?query=up", "good", nil, nil)
		_ = resp.Body.Close()
		refused <- resp
	}()
	select {
	case got := <-refused:
		if got.StatusCode != http.StatusTooManyRequests || got.Header.Get("Retry-After") != "1" {
			t.Fatalf("concurrent request answered %d with Retry-After %q, want 429 with 1", got.StatusCode, got.Header.Get("Retry-After"))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent request of the same user reached the upstream")
	}
	hold("bob-token")
	once.Do(func() { close(release) })
	for range 2 {
		if got := <-held; got != http.StatusOK {
			t.Fatalf("held request answered %d", got)
		}
	}
}

func TestServerMetricsTenantStores(t *testing.T) {
	for _, tt := range []struct {
		name         string
		tenantStores bool
		want         string
	}{
		{"root tenant stores", false, "tenant-root"},
		{"store of the monitoring label", true, "tenant-a-store"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, Config{Metrics: MetricsConfig{RootTenant: "tenant-root", TenantStores: tt.tenantStores}}, promUpstream)
			if got := h.status(http.MethodGet, metricsRoot+"api/v1/query?query=up", "good"); got != http.StatusOK {
				t.Fatalf("query answered %d", got)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if len(h.tenants) != 1 || h.tenants[0] != tt.want || h.stores[0] != "shortterm" {
				t.Fatalf("read tenants %v, stores %v; want %s/shortterm", h.tenants, h.stores, tt.want)
			}
		})
		// An application root looks its pods and PVCs up before the query;
		// a lookup in another store would find none and narrow the query
		// to nothing.
		t.Run(tt.name+", application root", func(t *testing.T) {
			cfg := Config{Metrics: MetricsConfig{RootTenant: "tenant-root", TenantStores: tt.tenantStores}}
			h := newPolicyHarness(t, cfg, appMetricsUpstream([]string{"db-1"}, []string{"data-db-1"}, http.StatusOK), appPolicy, nil)
			if got := h.status(http.MethodGet, appRoot+"db.main/metrics/api/v1/query?query=up", "good"); got != http.StatusOK {
				t.Fatalf("query answered %d", got)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if len(h.tenants) != 3 {
				t.Fatalf("store calls %d, want the pod lookup, the PVC lookup and the query", len(h.tenants))
			}
			for _, tenant := range h.tenants {
				if tenant != tt.want {
					t.Fatalf("read tenants %v; want every call in %s", h.tenants, tt.want)
				}
			}
		})
	}
}

func TestServerMetricsTenantStoreUnresolved(t *testing.T) {
	h := newHarness(t, Config{Metrics: MetricsConfig{TenantStores: true}}, promUpstream)
	h.server.stores = failingStores{}
	if got := h.status(http.MethodGet, metricsRoot+"api/v1/query?query=up", "good"); got != http.StatusServiceUnavailable {
		t.Fatalf("unresolved store answered %d, want 503", got)
	}
	if n := len(h.requests()); n != 0 {
		t.Fatalf("upstream saw %d requests", n)
	}
}

// TestServerNoStore: a project without a telemetry store is told so, for
// logs and metrics alike and whether or not metrics come from tenant
// stores, and nothing is read from the root tenant's stores in its stead.
func TestServerNoStore(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tenantStores bool
		path         string
	}{
		{"logs", false, logsRoot + "query?query=*"},
		{"metrics from the root stores", false, metricsRoot + "api/v1/query?query=up"},
		{"metrics from tenant stores", true, metricsRoot + "api/v1/query?query=up"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{Metrics: MetricsConfig{RootTenant: "tenant-root", TenantStores: tc.tenantStores}}, promUpstream)
			h.server.stores = noStores{}
			resp := h.do(http.MethodGet, tc.path, "good", nil, nil)
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			code, body := resp.StatusCode, string(raw)
			if code != http.StatusConflict || body != "project has no telemetry store\n" {
				t.Fatalf("answered %d %q, want 409 %q", code, body, "project has no telemetry store\n")
			}
			if n := len(h.requests()); n != 0 {
				t.Fatalf("upstream saw %d requests", n)
			}
		})
	}
}

type noStores struct{}

func (noStores) Resolve(string) (string, error) { return "", ErrNoStore }

type failingStores struct{}

func (failingStores) Resolve(string) (string, error) {
	return "", errors.New("namespace cache not synced")
}

func TestDefaultMetricsUpstreamURL(t *testing.T) {
	s := NewServer(Config{ClusterDomain: "cozy.local"}, nil, nil, nil, nil)
	if got, want := s.cfg.Metrics.UpstreamURL("tenant-a", "shortterm"), "http://vmselect-shortterm.tenant-a.svc.cozy.local:8481/select/0/prometheus"; got != want {
		t.Fatalf("upstream = %s, want %s", got, want)
	}
}

// exportUpstream answers the series count with n series, the exact count
// and the export with lines series.
func exportUpstream(n, lines int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/query":
			_, _ = io.WriteString(w, `{"status":"success","isPartial":false,"data":{"resultType":"vector","result":[{"metric":{},"value":[1,"`+strconv.Itoa(lines)+`"]}]}}`)
		case "/api/v1/series":
			data := make([]string, min(n, mustAtoi(r.PostForm.Get("limit"))))
			for i := range data {
				data[i] = `{"__name__":"up","i":"` + strconv.Itoa(i) + `"}`
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":[`+strings.Join(data, ",")+`]}`)
		case "/api/v1/export":
			w.Header().Set("Content-Type", "application/stream+json")
			for i := range lines {
				_, _ = io.WriteString(w, `{"metric":{"__name__":"up","i":"`+strconv.Itoa(i)+`"},"values":[1],"timestamps":[1]}`+"\n")
			}
		}
	}
}

func mustAtoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		panic(err)
	}
	return n
}

func TestServerMetricsExport(t *testing.T) {
	path := metricsRoot + "api/v1/export?match[]=up&start=" + unix(testNow.Add(-time.Hour))

	h := newHarness(t, Config{}, exportUpstream(3, 3))
	resp := h.do(http.MethodGet, path, "good", nil, nil)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Count(string(body), "\n") != 3 {
		t.Fatalf("export at the cap answered %d with %q", resp.StatusCode, body)
	}
	reqs := h.requests()
	if len(reqs) != 2 || reqs[0].path != "/api/v1/series" || reqs[1].path != "/api/v1/export" {
		t.Fatalf("upstream requests = %+v", reqs)
	}
	if got := reqs[0].form.Get("limit"); got != "4" {
		t.Errorf("series count limit = %s, want the cap plus one", got)
	}
	for _, r := range reqs {
		if !slices.Equal(r.form["extra_filters[]"], wantMetricsScope) || !slices.Equal(r.form["match[]"], []string{"up"}) {
			t.Errorf("%s: scope %q, match %q", r.path, r.form["extra_filters[]"], r.form["match[]"])
		}
	}

	h = newHarness(t, Config{}, exportUpstream(4, 4))
	if got := h.status(http.MethodGet, path, "good"); got != http.StatusUnprocessableEntity {
		t.Errorf("export over the cap answered %d, want 422", got)
	}
	if reqs := h.requests(); len(reqs) != 2 || reqs[1].path != "/api/v1/query" {
		t.Errorf("export over the cap: upstream requests = %+v, want both counts only", reqs)
	}
}

// vmselect lists the series of whole UTC days, so a list over the cap
// decides nothing by itself: the series with samples in the window do.
func TestServerMetricsExportCountsExactWindow(t *testing.T) {
	start, end := testNow.Add(-time.Hour), testNow.Add(-55*time.Minute)
	path := metricsRoot + "api/v1/export?match[]=up&match[]=" + url.QueryEscape(`{job="a"} # b`) + "&start=" + unix(start) + "&end=" + unix(end)

	h := newHarness(t, Config{}, exportUpstream(4, 3))
	if got := h.status(http.MethodGet, path, "good"); got != http.StatusOK {
		t.Fatalf("export with 3 series in its window on a day of 4 answered %d, want 200", got)
	}
	reqs := h.requests()
	if len(reqs) != 3 || reqs[1].path != "/api/v1/query" || reqs[2].path != "/api/v1/export" {
		t.Fatalf("upstream requests = %+v", reqs)
	}
	form := reqs[1].form
	if got, want := form.Get("query"), "count(union(stale_samples_over_time(up\n[300001ms]) keep_metric_names,stale_samples_over_time({job=\"a\"} # b\n[300001ms]) keep_metric_names))"; got != want {
		t.Errorf("query = %q, want %q", got, want)
	}
	if got, want := form.Get("time"), formatTime(end); got != want {
		t.Errorf("time = %s, want the export's end %s", got, want)
	}
	if form.Get("nocache") != "1" {
		t.Error("without nocache vmselect shifts the window by its latency offset")
	}
	if !slices.Equal(form["extra_filters[]"], wantMetricsScope) {
		t.Errorf("scope = %q", form["extra_filters[]"])
	}

	exact := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/query" {
				exportUpstream(4, 0)(w, r)
				return
			}
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
	}
	for _, tc := range []struct {
		name string
		code int
		body string
		want int
		// message is what the answer has to say.
		message string
	}{
		{"no series in the window", http.StatusOK, `{"status":"success","data":{"result":[]}}`, http.StatusOK, ""},
		{"over a store limit", http.StatusUnprocessableEntity, `{"status":"error","error":"cannot select more than -search.maxSamplesPerQuery=1 samples"}`, http.StatusUnprocessableEntity, "narrow match[]"},
		{"match[] over the store's query length", http.StatusUnprocessableEntity, "{\"status\":\"error\",\"error\":\"too long query; got 19843 bytes; mustn't exceed `-search.maxQueryLen=16384` bytes\"}", http.StatusUnprocessableEntity, "match[] is too long"},
		{"store timeout", http.StatusUnprocessableEntity, `{"status":"error","error":"timeout exceeded during the query: 30s; -search.maxQueryDuration"}`, http.StatusGatewayTimeout, ""},
		{"vmstorage timeout", http.StatusServiceUnavailable, `{"status":"error","error":"cannot execute funcName=\"search_v7\" on vmstorage \"10.0.0.1:8401\" with timeout 3.000 seconds (elapsed 5.010 seconds); the timeout can be adjusted with ` + "`-search.maxQueryDuration`" + ` command-line flag"}`, http.StatusGatewayTimeout, ""},
		{"store failure", http.StatusUnprocessableEntity, `{"status":"error","error":"cannot fetch data from vmstorage-0"}`, http.StatusBadGateway, ""},
		{"partial", http.StatusOK, `{"status":"success","isPartial":true,"data":{"result":[{"value":[1,"1"]}]}}`, http.StatusBadGateway, ""},
		{"status error", http.StatusOK, `{"status":"error"}`, http.StatusBadGateway, ""},
		{"truncated", http.StatusOK, `{"status":"success"`, http.StatusBadGateway, ""},
		{"no value", http.StatusOK, `{"status":"success","data":{"result":[{}]}}`, http.StatusBadGateway, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{}, exact(tc.code, tc.body))
			resp := h.do(http.MethodGet, path, "good", nil, nil)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want || !strings.Contains(string(body), tc.message) {
				t.Fatalf("answered %d %q, want %d with %q", resp.StatusCode, body, tc.want, tc.message)
			}
		})
	}
}

// A series created between the count and the export must not lift the
// cap: the stream is cut rather than completed, and counted as cut.
func TestServerMetricsExportCutPastCap(t *testing.T) {
	h := newHarness(t, Config{}, exportUpstream(3, 5))
	req, _ := http.NewRequest(http.MethodGet, h.proxy.URL+metricsRoot+"api/v1/export?match[]=up&start="+unix(testNow.Add(-time.Hour)), nil)
	req.Header.Set("Authorization", "Bearer good")
	// The cut can come before the headers are flushed or after; either
	// way the connection breaks instead of the stream completing.
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("export answered %d %q, want a 200 that is cut", resp.StatusCode, body)
		}
		if readErr == nil {
			t.Fatalf("stream past the cap completed with %d lines", strings.Count(string(body), "\n"))
		}
		if n := strings.Count(string(body), "\n"); n != 3 {
			t.Fatalf("%d lines sent before the cut, want the cap of 3", n)
		}
	}
	waitCounted(t, h, "cut")
}

// waitCounted waits for the one request of h to be counted under code.
// ServeHTTP counts it just before it aborts the connection, which the
// client may see first.
func waitCounted(t *testing.T, h *harness, code string) {
	t.Helper()
	counter := h.server.requests.WithLabelValues(NamespaceMetrics.String(), code)
	for deadline := time.Now().Add(5 * time.Second); testutil.ToFloat64(counter) == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if got := testutil.ToFloat64(counter); got != 1 {
		t.Fatalf("requests counted as %s = %v, want 1", code, got)
	}
}

// An export broken off after its first line must not count as the 200 it
// started as, unless it was the client that left.
func TestServerMetricsExportAborted(t *testing.T) {
	path := metricsRoot + "api/v1/export?match[]=up&start=" + unix(testNow.Add(-time.Hour))
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		// after runs in the store once its first line is out.
		after       func(r *http.Request)
		clientLeave bool
		code        string
	}{
		{"by the store", 0, func(*http.Request) { panic(http.ErrAbortHandler) }, false, "aborted"},
		{"at the request deadline", 300 * time.Millisecond, func(r *http.Request) { <-r.Context().Done() }, false, "aborted"},
		{"by the client", 0, func(r *http.Request) { <-r.Context().Done() }, true, "200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{RequestTimeout: tc.timeout}, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/export" {
					exportUpstream(1, 1)(w, r)
					return
				}
				// Past the server's write buffer, so the client sees it.
				_, _ = io.WriteString(w, `{"metric":{"x":"`+strings.Repeat("x", 64<<10)+`"}}`+"\n")
				w.(http.Flusher).Flush()
				tc.after(r)
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.proxy.URL+path, nil)
			req.Header.Set("Authorization", "Bearer good")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if tc.clientLeave {
				if _, err := io.ReadFull(resp.Body, make([]byte, 1024)); err != nil {
					t.Fatal(err)
				}
				cancel()
			} else if _, err := io.ReadAll(resp.Body); err == nil {
				t.Error("the client read a broken-off export as a complete one")
			}
			waitCounted(t, h, tc.code)
		})
	}
}

// fatSeriesUpstream answers like vmselect: the series list cut at limit,
// each label set about pad bytes, and one export line per series.
func fatSeriesUpstream(n, pad int) http.HandlerFunc {
	filler := strings.Repeat("x", pad)
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/series":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","isPartial":false,"data":[`)
			for i := range min(n, mustAtoi(r.PostForm.Get("limit"))) {
				if i > 0 {
					_, _ = io.WriteString(w, ",")
				}
				_, _ = io.WriteString(w, `{"__name__":"up","id":"`+filler+`","i":"`+strconv.Itoa(i)+`"}`)
			}
			_, _ = io.WriteString(w, `]}`)
		case "/api/v1/query":
			_, _ = io.WriteString(w, `{"status":"success","data":{"result":[{"metric":{},"value":[1,"`+strconv.Itoa(n)+`"]}]}}`)
		case "/api/v1/export":
			for i := range n {
				_, _ = io.WriteString(w, `{"metric":{"i":"`+strconv.Itoa(i)+`"},"values":[1],"timestamps":[1]}`+"\n")
			}
		}
	}
}

// The count of a cap-sized list of large label sets runs past any fixed
// byte budget for the answer; it must still tell under the cap from over.
func TestServerMetricsExportCountsLargeLabelSets(t *testing.T) {
	lim := testMetricsLimits()
	lim.MaxExportSeries = 10000
	path := metricsRoot + "api/v1/export?match[]=up&start=" + unix(testNow.Add(-time.Hour))
	for _, tc := range []struct {
		series, want int
	}{
		{9500, http.StatusOK},
		{10001, http.StatusUnprocessableEntity},
	} {
		h := newHarness(t, Config{Metrics: MetricsConfig{Limits: lim}}, fatSeriesUpstream(tc.series, 1000))
		if got := h.status(http.MethodGet, path, "good"); got != tc.want {
			t.Errorf("%d series of ~1 KiB answered %d, want %d", tc.series, got, tc.want)
		}
	}
}

func TestServerMetricsExportCountAnswers(t *testing.T) {
	path := metricsRoot + "api/v1/export?match[]=up&start=" + unix(testNow.Add(-time.Hour))
	seriesAnswer := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/series" {
				exportUpstream(1, 1)(w, r)
				return
			}
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
	}
	for _, tc := range []struct {
		name     string
		upstream http.HandlerFunc
		want     int
	}{
		// Without the export's window vmselect counts the last five
		// minutes only, and an export over the cap would pass.
		{"counted over the export's window", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/series" && (r.PostForm.Get("start") == "" || r.PostForm.Get("end") == "") {
				exportUpstream(1, 1)(w, r)
				return
			}
			exportUpstream(4, 4)(w, r)
		}, http.StatusUnprocessableEntity},
		{"store refuses the count", seriesAnswer(http.StatusUnprocessableEntity, `{"status":"error","error":"bad selector"}`), http.StatusUnprocessableEntity},
		{"partial count", seriesAnswer(http.StatusOK, `{"status":"success","isPartial":true,"data":[{"__name__":"up"}]}`), http.StatusBadGateway},
		{"count status error", seriesAnswer(http.StatusOK, `{"status":"error","data":[]}`), http.StatusBadGateway},
		{"truncated count", seriesAnswer(http.StatusOK, `{"status":"success","data":[{"__name__":"up"}`), http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{}, tc.upstream)
			if got := h.status(http.MethodGet, path, "good"); got != tc.want {
				t.Fatalf("answered %d, want %d", got, tc.want)
			}
			for _, r := range h.requests() {
				if r.path == "/api/v1/export" {
					t.Fatalf("a refused export reached the store")
				}
			}
		})
	}
}

// A day of pod churn takes the series list past vmselect's own limit while
// the export's window holds few series, so that refusal is counted exactly.
func TestServerMetricsExportPastStoreSeriesLimit(t *testing.T) {
	const limitError = `{"status":"error","error":"cannot search metric names on vmstorage vmstorage-shortterm-0: the number of matching timeseries exceeds 30000; either narrow down the search or increase -search.max* command-line flag values at vmselect"}`
	const slowList = `{"status":"error","error":"cannot execute funcName=\"searchMetricNames_v3\" on vmstorage \"10.0.0.1:8401\" with timeout 5.000 seconds (elapsed 7.012 seconds); the timeout can be adjusted with -search.maxLabelsAPIDuration command-line flag"}`
	path := metricsRoot + "api/v1/export?match[]=up&start=" + unix(testNow.Add(-time.Hour))
	upstream := func(listCode int, list string, exactCode, lines int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v1/series":
				w.WriteHeader(listCode)
				_, _ = io.WriteString(w, list)
			case r.URL.Path == "/api/v1/query" && exactCode != http.StatusOK:
				w.WriteHeader(exactCode)
				_, _ = io.WriteString(w, limitError)
			default:
				exportUpstream(0, lines)(w, r)
			}
		}
	}
	list, exact, export := "/api/v1/series", "/api/v1/query", "/api/v1/export"
	for _, tc := range []struct {
		name     string
		upstream http.HandlerFunc
		want     int
		wantBody string
		paths    []string
	}{
		{"few series in the window", upstream(http.StatusUnprocessableEntity, limitError, http.StatusOK, 3), http.StatusOK, "", []string{list, exact, export}},
		{"list out of time", upstream(http.StatusServiceUnavailable, slowList, http.StatusOK, 3), http.StatusOK, "", []string{list, exact, export}},
		{"over the cap in the window", upstream(http.StatusUnprocessableEntity, limitError, http.StatusOK, 4), http.StatusUnprocessableEntity, "more than 3 series", []string{list, exact}},
		{"exact count refused too", upstream(http.StatusUnprocessableEntity, limitError, http.StatusUnprocessableEntity, 0), http.StatusUnprocessableEntity, "reads too much to count", []string{list, exact}},
		{"another refusal is the client's to read", upstream(http.StatusUnprocessableEntity, `{"status":"error","error":"bad selector"}`, http.StatusOK, 3), http.StatusUnprocessableEntity, "bad selector", []string{list}},
		{"another status is not the limit", upstream(http.StatusServiceUnavailable, limitError, http.StatusOK, 3), http.StatusServiceUnavailable, "", []string{list}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{}, tc.upstream)
			resp := h.do(http.MethodGet, path, "good", nil, nil)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want || !strings.Contains(string(body), tc.wantBody) {
				t.Errorf("answered %d %q, want %d with %q", resp.StatusCode, body, tc.want, tc.wantBody)
			}
			if tc.want == http.StatusUnprocessableEntity && strings.Contains(string(body), "vmstorage") {
				t.Errorf("the answer names the store's pods: %q", body)
			}
			var got []string
			for _, r := range h.requests() {
				got = append(got, r.path)
			}
			if !slices.Equal(got, tc.paths) {
				t.Errorf("store saw %q, want %q", got, tc.paths)
			}
		})
	}
}

func TestLineCap(t *testing.T) {
	var out strings.Builder
	c := &lineCap{w: &out, left: 2}
	for _, chunk := range []string{"a", "b\nc", "\n", "d"} {
		if _, err := c.Write([]byte(chunk)); err != nil {
			if out.String() != "ab\nc\n" {
				t.Fatalf("wrote %q before refusing", out.String())
			}
			return
		}
	}
	t.Fatalf("third line accepted: %q", out.String())
}

const alertsRoot = "/apis/cozystack.io/v1alpha1/namespaces/tenant-a/alerts/"

// The alerts root reads the platform's VMAlert, whatever store the
// namespace has of its own and however far back the window reaches.
func TestServerAlertsReadsTheRootShortTermStore(t *testing.T) {
	cfg := Config{Metrics: MetricsConfig{
		RootTenant: "tenant-root", TenantStores: true,
		ShortTermStore: "shortterm", LongTermStore: "longterm", ShortTermRetention: 72 * time.Hour,
	}}
	h := newHarness(t, cfg, promUpstream)
	want := []string{`{__name__=~"ALERTS|ALERTS_FOR_STATE",alertgroup="managed-services",namespace="tenant-a"}`}
	hostile := "&extra_filters[]=" + url.QueryEscape(`{namespace="tenant-b"}`)
	for _, path := range []string{
		"api/v1/query?query=ALERTS" + hostile,
		"api/v1/query_range?query=ALERTS&step=600&start=" + unix(testNow.Add(-7*24*time.Hour)) + "&end=" + unix(testNow) + hostile,
	} {
		if got := h.status(http.MethodGet, alertsRoot+path, "good"); got != http.StatusOK {
			t.Fatalf("%s answered %d", path, got)
		}
	}
	for _, r := range h.requests() {
		if got := r.form["extra_filters[]"]; !slices.Equal(got, want) {
			t.Errorf("extra_filters[] = %q, want %q", got, want)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !slices.Equal(h.tenants, []string{"tenant-root", "tenant-root"}) || !slices.Equal(h.stores, []string{"shortterm", "shortterm"}) {
		t.Fatalf("read from %v %v", h.tenants, h.stores)
	}
	if got := *h.kube.lastSAR.Load().ResourceAttributes; got.Resource != "metrics" || got.Namespace != "tenant-a" {
		t.Fatalf("SubjectAccessReview = %+v", got)
	}
}

func TestServerAlertsRefusesAnotherNamespace(t *testing.T) {
	h := newHarness(t, Config{}, promUpstream)
	if got := h.status(http.MethodGet, strings.Replace(alertsRoot, "tenant-a", "tenant-b", 1)+"api/v1/query?query=ALERTS", "good"); got != http.StatusForbidden {
		t.Fatalf("answered %d, want 403", got)
	}
	if n := len(h.requests()); n != 0 {
		t.Fatalf("upstream saw %d requests", n)
	}
}
