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
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

const wantVMScope = `{namespace="tenant-a",__name__=~"kubevirt_vmi_.+"}`

func TestSelectsOnlyVMs(t *testing.T) {
	const cpu = "kubevirt_vmi_cpu_usage_seconds_total"
	for _, tc := range []struct {
		query string
		want  bool
	}{
		{cpu, true},
		{`max(rate(` + cpu + `{name="v"}[120s])) * 100`, true},
		{`(max(kubevirt_vmi_memory_available_bytes{name="v"}) - max(kubevirt_vmi_memory_usable_bytes{name="v"})) or max(kubevirt_vmi_memory_resident_bytes{name="v"})`, true},
		{`sum(max by (drive) (kubevirt_vmi_storage_iops_read_total{name="v"}))`, true},
		{`sum by (name) (sum_over_time((max by (name) (rate(` + cpu + `{name=~"a|b"}[5m])) * 100)[30d:1m])) / sum by (name) (count_over_time((max by (name) (rate(` + cpu + `{name=~"a|b"}[5m])) * 100)[30d:1m]))`, true},
		{`{__name__="` + cpu + `"}`, true},
		{`{"` + cpu + `"}`, true},
		{cpu + `{name="a" or name="b"}`, true},
		{`{__name__="kubevirt_vmi_a" or __name__="kubevirt_vmi_b"}`, true},
		// MetricsQL gives the name to a branch that has none.
		{`{__name__="` + cpu + `" or name="v"}`, true},
		// Words of a template inside a string are not one.
		{cpu + `{name="web-with-db"}`, true},
		{cpu + `{name="ru\"ru("}`, true},

		{"up", false},
		{cpu + " or up", false},
		{"up or " + cpu, false},
		{cpu + ` * on (node) group_left () kube_node_info`, false},
		{`count(up) or vector(0)`, false},
		{`absent(container_memory_usage_bytes)`, false},
		{cpu + ` offset 5m unless up[5m]`, false},
		{`{__name__=~"kubevirt_vmi_.*"}`, false},
		{`{__name__!="up"}`, false},
		{cpu + `{__name__="up"}`, false},
		{`{name="v"}`, false},
		{`{__name__="` + cpu + `" or __name__="up"}`, false},
		{`{__name__="` + cpu + `" or __name__=~"up|x"}`, false},
		{`{}`, false},
		{"kubevirt_vm_info", false},
		{"kubevirt_vmi", false},
		{"KUBEVIRT_VMI_x", false},
		{"vector(1)", false},
		{"1", false},
		{"", false},
		{cpu + "{", false},
		// Not expanded, so never a VM request, whatever they hold.
		{`WITH (x = up) x`, false},
		{`WITH (x = ` + cpu + `) x`, false},
		{`ru(` + cpu + `, up)`, false},
		{`r\u(` + cpu + `, up)`, false},
		{cpu + " # with", false},
	} {
		if got := selectsOnlyVMs(tc.query); got != tc.want {
			t.Errorf("%s: only VMs = %v, want %v", tc.query, got, tc.want)
		}
	}
}

// Each level of these doubles what metricsql.Parse builds; it must not see
// them. A hundred levels would outlive the test.
func TestSelectsOnlyVMsTemplateBombs(t *testing.T) {
	ru, ttf, with := "kubevirt_vmi_a", "kubevirt_vmi_a", "WITH (x0 = kubevirt_vmi_a"
	for i := range 100 {
		ru, ttf = "RU (kubevirt_vmi_a, "+ru+")", "ttf("+ttf+")"
		with += ", x" + strconv.Itoa(i+1) + " = x" + strconv.Itoa(i) + " + x" + strconv.Itoa(i)
	}
	for _, q := range []string{ru, ttf, with + ") x100"} {
		done := make(chan bool, 1)
		go func() { done <- selectsOnlyVMs(q) }()
		select {
		case got := <-done:
			if got {
				t.Errorf("%.40s... taken for a VM request", q)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%.40s... still parsing", q)
		}
	}
}

// vmEndpoints is a VM request for every endpoint that can carry one.
func vmEndpoints() map[string]url.Values {
	hourAgo, now := unix(testNow.Add(-time.Hour)), unix(testNow)
	return map[string]url.Values{
		"api/v1/query":             {"query": {"kubevirt_vmi_a"}},
		"api/v1/query_range":       {"query": {"kubevirt_vmi_a"}, "start": {hourAgo}, "end": {now}, "step": {"60"}},
		"api/v1/series":            {"match[]": {"kubevirt_vmi_a", "kubevirt_vmi_b"}},
		"api/v1/labels":            {"match[]": {"kubevirt_vmi_a"}},
		"api/v1/label/name/values": {"match[]": {"kubevirt_vmi_a"}},
		"api/v1/export":            {"match[]": {"kubevirt_vmi_a"}, "start": {hourAgo}},
	}
}

func noStoreHarness(t *testing.T, tenantStores bool, upstream http.HandlerFunc) *harness {
	h := newHarness(t, Config{Metrics: MetricsConfig{RootTenant: "tenant-root", TenantStores: tenantStores}}, upstream)
	h.server.stores = noStores{}
	return h
}

func answer(t *testing.T, resp *http.Response) (int, string) {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// TestServerVMMetricsWithoutStore: without a store of its own a namespace
// reads its VMs' series, and nothing else, from the root tenant's stores,
// whatever filters the client adds.
func TestServerVMMetricsWithoutStore(t *testing.T) {
	series := []struct {
		labels  map[string]string
		visible bool
	}{
		{map[string]string{"__name__": "kubevirt_vmi_a", "namespace": "tenant-a"}, true},
		{map[string]string{"__name__": "kubevirt_vmi_a", "namespace": "tenant-b"}, false},
		{map[string]string{"__name__": "kubevirt_vmi_a", "namespace": "cozy-kubevirt", "exported_namespace": "tenant-a"}, false},
		{map[string]string{"__name__": "up", "namespace": "tenant-a"}, false},
	}
	for _, tenantStores := range []bool{false, true} {
		for endpoint, params := range vmEndpoints() {
			t.Run(endpoint+", tenant stores "+strconv.FormatBool(tenantStores), func(t *testing.T) {
				upstream := promUpstream
				if endpoint == exportEndpoint {
					upstream = exportUpstream(1, 1)
				}
				h := noStoreHarness(t, tenantStores, upstream)
				form := cloneValues(params)
				hostile := url.Values{}
				for _, k := range []string{"extra_filters", "extra_filters[]"} {
					form.Add(k, `{namespace=~".+"}`)
					hostile.Add(k, `{__name__=~".+"}`)
				}
				form.Add("extra_label", "namespace=tenant-b")
				hostile.Add("extra_label", "__name__=up")
				if code, body := answer(t, h.do(http.MethodPost, metricsRoot+endpoint+"?"+hostile.Encode(), "good", form, nil)); code != http.StatusOK {
					t.Fatalf("answered %d %q", code, body)
				}
				reqs := h.requests()
				if len(reqs) == 0 || reqs[len(reqs)-1].path != "/"+endpoint {
					t.Fatalf("store saw %+v", reqs)
				}
				for _, r := range reqs {
					if !slices.Equal(r.form["extra_filters[]"], []string{wantVMScope}) {
						t.Errorf("%s: extra_filters[] = %q, want %q", r.path, r.form["extra_filters[]"], wantVMScope)
					}
					if r.form.Has("extra_filters") || r.form.Has("extra_label") {
						t.Errorf("%s: a client filter reached the store: %v", r.path, r.form)
					}
				}
				h.mu.Lock()
				defer h.mu.Unlock()
				for _, tenant := range h.tenants {
					if tenant != "tenant-root" {
						t.Errorf("read the stores of %s", tenant)
					}
				}
			})
		}
	}
	for _, s := range series {
		in := url.Values{"extra_filters[]": {wantVMScope}, "match[]": {`{__name__=~".*"}`}}
		if got := vmselectSelects(t, in, s.labels); got != s.visible {
			t.Errorf("series %v visible = %v, want %v", s.labels, got, s.visible)
		}
	}
}

// The rest stays a 409: an empty 200 would tell the client that the
// project has a store with nothing in it.
func TestServerOtherMetricsWithoutStore(t *testing.T) {
	for endpoint, params := range vmEndpoints() {
		key := "match[]"
		if params.Has("query") {
			key = "query"
		}
		mixed := map[string][]string{
			"another series":    {"up"},
			"a second selector": {"kubevirt_vmi_a or up"},
			"a name by regexp":  {`{__name__=~"kubevirt_vmi_.*"}`},
			"an or branch":      {`{__name__="kubevirt_vmi_a" or __name__="up"}`},
		}
		if key == "match[]" {
			mixed["a second match[]"] = []string{"kubevirt_vmi_a", "up"}
			if endpoint != "api/v1/series" && endpoint != exportEndpoint {
				mixed["no match[]"] = nil
			}
		}
		for name, exprs := range mixed {
			t.Run(endpoint+", "+name, func(t *testing.T) {
				h := noStoreHarness(t, true, promUpstream)
				form := cloneValues(params)
				form[key] = exprs
				if code, body := answer(t, h.do(http.MethodPost, metricsRoot+endpoint, "good", form, nil)); code != http.StatusConflict || body != ErrNoStore.Error()+"\n" {
					t.Errorf("answered %d %q, want 409 %q", code, body, ErrNoStore)
				}
				if n := len(h.requests()); n != 0 {
					t.Errorf("store saw %d requests", n)
				}
			})
		}
	}
}

// An application root cannot tell a VM's series by pod, so it answers as
// before.
func TestServerApplicationVMMetricsWithoutStore(t *testing.T) {
	h := newPolicyHarness(t, Config{Metrics: MetricsConfig{RootTenant: "tenant-root"}}, promUpstream, appPolicy, nil)
	h.server.stores = noStores{}
	if got := h.status(http.MethodGet, appRoot+"db.main/metrics/api/v1/query?query=kubevirt_vmi_a", "good"); got != http.StatusConflict {
		t.Errorf("answered %d, want 409", got)
	}
}

// The limits of the metrics root hold for VM requests without a store.
func TestServerVMMetricsWithoutStoreLimits(t *testing.T) {
	long := "kubevirt_vmi_a{name=\"" + strings.Repeat("x", maxSelectorLen) + "\"}"
	hourAgo := unix(testNow.Add(-time.Hour))
	for _, tc := range []struct {
		name, endpoint string
		form           url.Values
		upstream       http.HandlerFunc
		message        string
	}{
		{"query length", "api/v1/query", url.Values{"query": {long}}, promUpstream, "exceeds the limit of 16384"},
		{"match[] length", "api/v1/series", url.Values{"match[]": {"kubevirt_vmi_a", long}}, promUpstream, "exceeds the limit of 16384"},
		{"nesting", "api/v1/query", url.Values{"query": {strings.Repeat("(", 300000)}}, promUpstream, "exceeds the limit of 16384"},
		{"export series", "api/v1/export", url.Values{"match[]": {"kubevirt_vmi_a"}, "start": {hourAgo}}, exportUpstream(4, 4), "more than 3 series"},
		{"range", "api/v1/query_range", url.Values{"query": {"kubevirt_vmi_a"}, "start": {"0"}, "end": {unix(testNow)}, "step": {"1d"}}, promUpstream, "range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := noStoreHarness(t, true, tc.upstream)
			if code, body := answer(t, h.do(http.MethodPost, metricsRoot+tc.endpoint, "good", tc.form, nil)); code != http.StatusUnprocessableEntity || !strings.Contains(body, tc.message) {
				t.Errorf("answered %d %q, want 422 with %q", code, body, tc.message)
			}
		})
	}
}

// A namespace whose tenant has a store reads its VMs there, with the whole
// namespace scope.
func TestServerVMMetricsWithStore(t *testing.T) {
	h := newHarness(t, Config{Metrics: MetricsConfig{RootTenant: "tenant-root", TenantStores: true}}, promUpstream)
	if got := h.status(http.MethodGet, metricsRoot+"api/v1/query?query=kubevirt_vmi_a", "good"); got != http.StatusOK {
		t.Fatalf("answered %d", got)
	}
	if got := h.requests()[0].form["extra_filters[]"]; !slices.Equal(got, wantMetricsScope) {
		t.Errorf("scope = %q, want %q", got, wantMetricsScope)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !slices.Equal(h.tenants, []string{"tenant-a-store"}) {
		t.Errorf("read the stores of %v", h.tenants)
	}
}

type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

// Where the root tenant runs no Monitoring its stores have no Services.
// Only that is a project without a store; a failing DNS or store is not.
func TestServerVMMetricsRootWithoutStores(t *testing.T) {
	notFound := &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", IsNotFound: true}}
	for _, tc := range []struct {
		name   string
		err    error
		absent bool
		asked  bool
		want   int
	}{
		{"no Service", notFound, true, true, http.StatusConflict},
		{"no vmselect pods", notFound, false, true, http.StatusBadGateway},
		{"DNS timeout", &net.DNSError{Err: "i/o timeout", IsTimeout: true, IsTemporary: true}, true, false, http.StatusBadGateway},
		{"DNS failure", &net.DNSError{Err: "server misbehaving", IsTemporary: true}, true, false, http.StatusBadGateway},
		{"connection refused", errors.New("connection refused"), true, false, http.StatusBadGateway},
	} {
		for endpoint, params := range vmEndpoints() {
			t.Run(tc.name+", "+endpoint, func(t *testing.T) {
				h := noStoreHarness(t, true, nil)
				h.server.cfg.ClusterDomain = "cozy.local"
				h.server.client.Transport = failingTransport{tc.err}
				var asked []string
				h.server.hostAbsent = func(_ context.Context, host string) bool {
					asked = append(asked, host)
					return tc.absent
				}
				if code, body := answer(t, h.do(http.MethodPost, metricsRoot+endpoint, "good", params, nil)); code != tc.want {
					t.Errorf("answered %d %q, want %d", code, body, tc.want)
				}
				var want []string
				if tc.asked {
					want = []string{"vminsert-shortterm.tenant-root.svc.cozy.local"}
				}
				if !slices.Equal(asked, want) {
					t.Errorf("asked DNS for %q, want %q", asked, want)
				}
			})
		}
	}
	// A namespace that has a store of its own never loses it to DNS.
	h := newHarness(t, Config{Metrics: MetricsConfig{RootTenant: "tenant-root", TenantStores: true}}, nil)
	h.server.client.Transport = failingTransport{notFound}
	h.server.hostAbsent = func(context.Context, string) bool { return true }
	if got := h.status(http.MethodGet, metricsRoot+"api/v1/query?query=kubevirt_vmi_a", "good"); got != http.StatusBadGateway {
		t.Errorf("unresolved store of the tenant's own answered %d, want 502", got)
	}
}

// TestHostAbsent runs the lookup against a DNS server that answers without
// records, by response code, or not at all.
func TestHostAbsent(t *testing.T) {
	const noError, servFail, nxDomain, silent = 0, 2, 3, -1
	for _, tc := range []struct {
		name    string
		a, aaaa int
		want    bool
	}{
		{"name does not exist", nxDomain, nxDomain, true},
		{"server failure", servFail, servFail, false},
		{"A lost, AAAA without records", silent, noError, false},
		{"A failed, AAAA without records", servFail, noError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			go func() {
				buf := make([]byte, 1500)
				for {
					n, from, err := conn.ReadFrom(buf)
					if err != nil {
						return
					}
					// The question starts at 12; its type follows the
					// name's closing zero.
					end := 12 + strings.IndexByte(string(buf[12:n]), 0)
					code := tc.a
					if buf[end+2] == 28 {
						code = tc.aaaa
					}
					if code == silent {
						continue
					}
					reply := slices.Clone(buf[:end+5])
					reply[2] |= 0x80
					reply[3] = 0x80 | byte(code)
					copy(reply[6:12], make([]byte, 6))
					_, _ = conn.WriteTo(reply, from)
				}
			}()
			r := &net.Resolver{PreferGo: true, StrictErrors: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "udp", conn.LocalAddr().String())
			}}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			if got := hostAbsent(ctx, r, "vminsert-shortterm.tenant-root.svc.cozy.local"); got != tc.want {
				t.Errorf("absent = %v, want %v", got, tc.want)
			}
		})
	}
}

// The root tenant's stores hold the VM series of tenant namespaces only
// while platformSeries names them.
func TestPlatformSeriesKeepVMs(t *testing.T) {
	raw, err := os.ReadFile("../../packages/system/monitoring-agents/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		PlatformSeries []string `json:"platformSeries"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(values.PlatformSeries, func(re string) bool {
		return regexp.MustCompile("^(?:" + re + ")$").MatchString(vmSeriesPrefix + "x")
	}) {
		t.Errorf("no platformSeries pattern takes %s*", vmSeriesPrefix)
	}
}
