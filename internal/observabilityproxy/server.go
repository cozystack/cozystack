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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// tailChunkBytes bounds the memory one tail holds: a longer line is passed
// on in pieces and flushed once its end arrives.
const tailChunkBytes = 64 << 10

// errTailIdle cancels a tail that received nothing for the idle timeout;
// it wraps DeadlineExceeded so a store that never answered reads as 504.
var errTailIdle = fmt.Errorf("tail idle: %w", context.DeadlineExceeded)

// errAborted ends a response whose status line already went out by
// cutting the connection, so a client sees a broken body instead of a
// complete one with lines missing.
var errAborted = &HTTPError{Code: http.StatusBadGateway, Message: "response aborted"}

// errExportCut aborts an export that outgrew its series cap after
// checkExportSeries counted it; it is counted under code "cut" so that
// truncated exports show apart from the 200s they started as.
var errExportCut = &HTTPError{Code: http.StatusBadGateway, Message: "export cut at its series cap"}

// errExportAborted ends an export the store broke off or a deadline cut;
// counted under code "aborted" for the same reason. An export its client
// left is an errAborted: nothing went wrong on this side.
var errExportAborted = &HTTPError{Code: http.StatusBadGateway, Message: "export aborted"}

// errSeriesCap is the write error of a lineCap at its cap.
var errSeriesCap = errors.New("export exceeded its series cap")

// maxFormBytes bounds a POST body; LogsQL queries are a few KiB at most.
const maxFormBytes = 1 << 20

// Config is the runtime configuration of the proxy handler.
type Config struct {
	ClusterDomain string
	// UpstreamURL maps a store namespace to the vlselect base URL; nil
	// means the in-cluster Service of the "generic" logs storage.
	UpstreamURL     func(store string) string
	Logs            LogsLimits
	Metrics         MetricsConfig
	Limiter         LimiterConfig
	RequestTimeout  time.Duration
	TailIdleTimeout time.Duration
}

// StoreLookup resolves a request namespace to the tenant namespace whose
// stores hold its logs, and its metrics where MetricsConfig.TenantStores is
// set.
type StoreLookup interface {
	Resolve(namespace string) (string, error)
}

// Server serves the tenant observability roots.
type Server struct {
	cfg    Config
	auth   *Authorizer
	stores StoreLookup
	kinds  KindLookup
	client *http.Client
	limits *limiter
	now    func() time.Time
	// hostAbsent reports whether DNS says that a host does not exist.
	hostAbsent func(ctx context.Context, host string) bool
	requests   *prometheus.CounterVec
}

func NewServer(cfg Config, auth *Authorizer, stores StoreLookup, kinds KindLookup, reg prometheus.Registerer) *Server {
	if cfg.UpstreamURL == nil {
		domain := cfg.ClusterDomain
		cfg.UpstreamURL = func(store string) string {
			return fmt.Sprintf("http://vlselect-generic.%s.svc.%s:9471", store, domain)
		}
	}
	if cfg.Metrics.UpstreamURL == nil {
		domain := cfg.ClusterDomain
		cfg.Metrics.UpstreamURL = func(tenant, store string) string {
			return fmt.Sprintf("http://vmselect-%s.%s.svc.%s:8481/select/0/prometheus", store, tenant, domain)
		}
	}
	s := &Server{
		cfg:    cfg,
		auth:   auth,
		stores: stores,
		kinds:  kinds,
		// No client timeout: it would cut live tails. Non-tail requests are
		// bounded by a context deadline instead.
		client: &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()},
		limits: newLimiter(cfg.Limiter),
		now:    time.Now,
		hostAbsent: func(ctx context.Context, host string) bool {
			return hostAbsent(ctx, &net.Resolver{PreferGo: true, StrictErrors: true}, host)
		},
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "observability_proxy_requests_total",
			Help: "Requests served, by route kind and status code; an export broken off after its 200 counts as cut (at its series cap) or aborted (by the store or a deadline).",
		}, []string{"route", "code"}),
	}
	if reg != nil {
		reg.MustRegister(s.requests, prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "observability_proxy_open_tails",
			Help: "Live tails currently open.",
		}, func() float64 { return float64(s.limits.openTails()) }))
	}
	return s
}

type statusRecorder struct {
	http.ResponseWriter
	code int
	// bodyRead is set once readForm has read the whole body.
	bodyRead bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := &statusRecorder{ResponseWriter: w}
	// The listener has no ReadTimeout, which would cut tails, so the body
	// is bounded from here; readForm lifts the deadline once it has read
	// the body. A refusal sent before that leaves the deadline in place.
	if s.cfg.RequestTimeout > 0 {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.cfg.RequestTimeout))
	}
	route, herr := ParseRoute(r.URL.EscapedPath())
	if herr == nil {
		herr = s.serve(rec, r, route)
	}
	aborted := herr == errAborted || herr == errExportCut || herr == errExportAborted
	if herr != nil && !aborted {
		// net/http drains up to 256 KiB of an unread body before it sends
		// the headers; closing the connection instead answers a refusal at
		// once rather than after a body that may never come.
		if r.ContentLength != 0 && !rec.bodyRead {
			rec.Header().Set("Connection", "close")
		}
		writeError(rec, herr)
	}
	code := strconv.Itoa(rec.code)
	switch herr {
	case errExportCut:
		code = "cut"
	case errExportAborted:
		code = "aborted"
	}
	s.requests.WithLabelValues(route.Kind.String(), code).Inc()
	if aborted {
		panic(http.ErrAbortHandler)
	}
}

func writeError(w http.ResponseWriter, e *HTTPError) {
	if e.Code == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="cozystack"`)
	}
	http.Error(w, e.Message, e.Code)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, route Route) *HTTPError {
	user, herr := s.authorize(r, route)
	if herr != nil {
		return herr
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		return errorf(http.StatusMethodNotAllowed, "method not allowed")
	}
	if wait, ok := s.limits.allowRate(user); !ok {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(math.Ceil(wait.Seconds())), 10))
		return errorf(http.StatusTooManyRequests, "request rate limit exceeded")
	}
	var kind string
	if route.Kind == ApplicationLog || route.Kind == ApplicationMetrics {
		if kind, herr = s.applicationKind(route.Plural); herr != nil {
			return herr
		}
	}
	if route.Kind == NamespaceMetrics || route.Kind == ApplicationMetrics || route.Kind == NamespaceAlerts {
		return s.serveMetrics(w, r, route, user, kind)
	}
	endpoint, ok := strings.CutPrefix(route.Endpoint, "select/logsql/")
	if !ok {
		return errorf(http.StatusNotFound, "not found")
	}
	tail := endpoint == "tail"
	acquire := s.limits.acquire
	if tail {
		acquire = s.limits.acquireTail
	}
	release, ok := acquire(user)
	if !ok {
		return tooManyConcurrent(w)
	}
	defer release()
	if herr := s.readForm(w, r); herr != nil {
		return herr
	}
	params, herr := BuildLogsParams(endpoint, r.Form, route.Namespace, s.now(), s.cfg.Logs)
	if herr != nil {
		return herr
	}
	if kind != "" {
		params.Add("extra_stream_filters", applicationStreamFilter(kind, route.Name))
	}

	store, err := s.stores.Resolve(route.Namespace)
	if err != nil {
		return storeError(route.Namespace, "log", err)
	}

	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	limit := s.cfg.RequestTimeout
	var idle *time.Timer
	if tail {
		// Started before the request, so a store that never sends the
		// headers is bounded as well as one that stops sending lines.
		if limit = s.cfg.TailIdleTimeout; limit > 0 {
			idle = time.AfterFunc(limit, func() { cancel(errTailIdle) })
			defer idle.Stop()
		}
	} else if limit > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, limit)
		defer stop()
	}
	tenant := http.Header{}
	tenant.Set("AccountID", "0")
	tenant.Set("ProjectID", "0")
	if tail {
		// vlselect holds even the headers of a gzip-encoded tail until the
		// first line; an explicit value stops the transport from asking for gzip.
		tenant.Set("Accept-Encoding", "identity")
	}
	resp, herr := s.post(ctx, r, s.cfg.UpstreamURL(store)+"/select/logsql/"+endpoint, params, "log store", tenant)
	if herr != nil {
		return herr
	}
	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	// Cancelling the upstream request does not interrupt a write to a
	// client that stopped reading; only a write deadline does. A tail
	// renews it before every line, so only a stalled client is cut; the
	// server clears it once the response is finished.
	rc := http.NewResponseController(w)
	arm := func() {}
	if tail && s.cfg.TailIdleTimeout > 0 {
		arm = func() { _ = rc.SetWriteDeadline(time.Now().Add(s.cfg.TailIdleTimeout)) }
	} else if deadline, ok := ctx.Deadline(); ok {
		_ = rc.SetWriteDeadline(deadline)
	}
	arm()
	w.WriteHeader(resp.StatusCode)
	if rc.Flush() != nil {
		return nil
	}
	if tail {
		s.streamLines(w, rc, resp.Body, idle, arm)
	} else if _, err := io.Copy(w, resp.Body); err != nil {
		slog.Debug("copying upstream response", "error", err)
		return errAborted
	}
	return nil
}

// serveMetrics scopes to the namespace, or with kind set to the application
// route.Name of that kind within it. The alerts root reads the root tenant's
// short-term store whatever the namespace's own is: the platform's VMAlert
// writes there.
func (s *Server) serveMetrics(w http.ResponseWriter, r *http.Request, route Route, user, kind string) *HTTPError {
	release, ok := s.limits.acquire(user)
	if !ok {
		return tooManyConcurrent(w)
	}
	defer release()
	if herr := s.readForm(w, r); herr != nil {
		return herr
	}
	now := s.now()
	alerts := route.Kind == NamespaceAlerts
	scope := s.cfg.Metrics.namespaceScope(route.Namespace)
	if alerts {
		scope = alertScope(route.Namespace)
	}
	req, herr := BuildMetricsParams(route.Endpoint, r.Form, scope, now, s.cfg.Metrics.Limits)
	if herr != nil {
		return herr
	}

	ctx := r.Context()
	if s.cfg.RequestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.cfg.RequestTimeout)
		defer cancel()
	}
	// Resolved with tenant stores off as well: a namespace without a store
	// is refused rather than read from the root tenant's, save for its VMs.
	tenant, err := s.cfg.Metrics.RootTenant, error(nil)
	if !alerts {
		tenant, err = s.stores.Resolve(route.Namespace)
	}
	fromRoot := alerts
	if errors.Is(err, ErrNoStore) && kind == "" {
		vms, herr := req.asksOnlyForVMs()
		if herr != nil {
			return herr
		}
		if vms {
			tenant, err, fromRoot = s.cfg.Metrics.RootTenant, nil, true
			req.setScope(vmScope(route.Namespace))
		}
	}
	if err != nil {
		return storeError(route.Namespace, "metrics", err)
	}
	store := metricsStore{tenant: s.cfg.Metrics.RootTenant, name: s.cfg.Metrics.store(req.start, now)}
	if s.cfg.Metrics.TenantStores {
		store.tenant = tenant
	}
	if alerts {
		store.name = s.cfg.Metrics.ShortTermStore
	}
	if kind != "" {
		selectors, herr := s.applicationScope(ctx, r, store, req, route.Namespace, kind, route.Name)
		if herr != nil {
			return herr
		}
		req.setScope(selectors)
	}
	maxSeries := 0
	if req.path == exportEndpoint {
		maxSeries = s.cfg.Metrics.Limits.MaxExportSeries
		if herr := s.checkExportSeries(ctx, r, store, req, maxSeries); herr != nil {
			return s.noRootStore(ctx, herr, store, fromRoot)
		}
	}
	resp, herr := s.post(ctx, r, s.cfg.Metrics.url(store)+"/"+req.path, req.params, "metrics store", nil)
	if herr != nil {
		return s.noRootStore(ctx, herr, store, fromRoot)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	// As for a bounded logs answer: the client must take it by the request
	// deadline, and a break-off cuts the connection.
	if deadline, ok := ctx.Deadline(); ok {
		_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	}
	w.WriteHeader(resp.StatusCode)
	var out io.Writer = w
	if maxSeries > 0 && resp.StatusCode == http.StatusOK {
		out = &lineCap{w: w, left: maxSeries}
	}
	if _, err := io.Copy(out, resp.Body); err != nil {
		if errors.Is(err, errSeriesCap) {
			slog.Warn("export cut at its series cap", "namespace", route.Namespace, "cap", maxSeries)
			return errExportCut
		}
		// A failed write cancels the request's context as a client that
		// left does, so a write that ran into the deadline is told apart by
		// its own error.
		left := r.Context().Err() != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, os.ErrDeadlineExceeded)
		if req.path == exportEndpoint && !left {
			slog.Warn("export aborted", "namespace", route.Namespace, "store", store.tenant, "error", err)
			return errExportAborted
		}
		slog.Debug("copying upstream response", "error", err)
		return errAborted
	}
	return nil
}

// noRootStore answers a VM or alerts request sent to the root tenant's stores as one
// without a store where the root tenant runs no Monitoring: its namespaces
// carry the same label as where it does, and only the missing Services tell
// them apart. The vmselect Service is headless, so its name is also gone
// while no vmselect pod runs; vminsert's has an address of its own and is
// asked instead, or an outage would read as a project without a store.
func (s *Server) noRootStore(ctx context.Context, herr *HTTPError, store metricsStore, fromRoot bool) *HTTPError {
	if fromRoot && herr.noSuchHost && s.hostAbsent(ctx, fmt.Sprintf("vminsert-%s.%s.svc.%s", store.name, store.tenant, s.cfg.ClusterDomain)) {
		return errorf(http.StatusConflict, "%s", ErrNoStore)
	}
	return herr
}

// hostAbsent asks DNS whether host does not exist. The dialer's own
// "no such host" is not proof: it also comes out when the A lookup timed
// out and AAAA, which an IPv4 Service does not have, was answered empty.
// StrictErrors keeps such a failure apart, and the final dot keeps the
// search domains out.
func hostAbsent(ctx context.Context, r *net.Resolver, host string) bool {
	_, err := r.LookupHost(ctx, strings.TrimSuffix(host, ".")+".")
	var dns *net.DNSError
	return errors.As(err, &dns) && dns.IsNotFound && !dns.IsTemporary && !dns.IsTimeout
}

// checkExportSeries refuses an export that matches more than limit series
// before any of it is sent, so the client gets a status it can act on
// instead of a cut stream. vmselect searches every matching series and
// only then cuts the list at limit, so the count costs a full series
// search; the answer is read as a stream and its elements are counted, not
// kept, so a list of large label sets under the cap is not refused for its
// size.
//
// vmselect rounds the window of that list to whole UTC days, so it also
// names series without a sample in the window. A list over limit is
// therefore only a reason to count exactly, which reads the samples of the
// whole window; an export under limit goes ahead on the list alone. The
// same rounding can take the list past vmselect's -search.maxSeries, and a
// slow one past its -search.maxLabelsAPIDuration, which no timeout sent
// here raises. The export has neither limit, so both refusals are counted
// exactly too.
func (s *Server) checkExportSeries(ctx context.Context, r *http.Request, store metricsStore, req metricsRequest, limit int) *HTTPError {
	params := url.Values{}
	for _, k := range []string{"match[]", "extra_filters[]", "start", "end", "timeout"} {
		params[k] = req.params[k]
	}
	params.Set("limit", strconv.Itoa(limit+1))
	resp, herr := s.post(ctx, r, s.cfg.Metrics.url(store)+"/api/v1/series", params, "metrics store", nil)
	if herr != nil {
		return herr
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		msg := readErrorMessage(resp.Body)
		if resp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(msg, seriesLimitError) ||
			strings.Contains(msg, "-search.maxLabelsAPIDuration") {
			return s.checkExportSeriesExact(ctx, r, store, req, limit)
		}
		// Any other refusal, a bad selector among them, reaches the client
		// as the export itself would have answered it.
		return errorf(resp.StatusCode, "%s", msg)
	}
	status, partial, count, err := countSeries(json.NewDecoder(resp.Body), limit)
	if err != nil {
		if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			return errorf(http.StatusGatewayTimeout, "metrics store did not answer in time")
		}
		return errorf(http.StatusBadGateway, "reading the export's series count: %v", err)
	}
	switch {
	case count > limit:
		return s.checkExportSeriesExact(ctx, r, store, req, limit)
	case status != "success":
		return errorf(http.StatusBadGateway, "metrics store answered status %q", status)
	case partial:
		return errorf(http.StatusBadGateway, "metrics store answered a partial series list")
	}
	return nil
}

// checkExportSeriesExact refuses an export of more than limit series that
// have a sample in its window. A match[] is pasted into the query as it
// came: vmselect echoes a bad selector in its error, so one that quotes
// one of those limits gets here unparsed and can close the call around it.
// That gains it nothing. The query then is one the client may send to
// api/v1/query itself, under the same scope and timeout, only its count is
// read, and the export still has vmselect parse the match[] and lineCap
// hold the cap.
func (s *Server) checkExportSeriesExact(ctx context.Context, r *http.Request, store metricsStore, req metricsRequest, limit int) *HTTPError {
	over := errorf(http.StatusUnprocessableEntity, "the export matches more than %d series; narrow match[] or the window", limit)
	params := url.Values{}
	for _, k := range []string{"extra_filters[]", "timeout"} {
		params[k] = req.params[k]
	}
	params.Set("query", exportCountQuery(req))
	params.Set("time", req.params.Get("end"))
	// Without it vmselect moves a query near its clock back by the latency
	// offset, and the window with it.
	params.Set("nocache", "1")
	resp, herr := s.post(ctx, r, s.cfg.Metrics.url(store)+"/api/v1/query", params, "metrics store", nil)
	if herr != nil {
		return herr
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// The text can name vmstorage nodes and flags, so it stays in the
		// log. vmselect answers 422 to its own failures too, and only a
		// -search.max* limit is one a narrower export gets past.
		msg := readErrorMessage(resp.Body)
		slog.Warn("exact export count refused by the store", "store", store.tenant, "status", resp.StatusCode, "error", msg)
		switch {
		// vmselect's own deadline and one it gave a vmstorage call are
		// worded apart; the second names only the flag.
		case strings.Contains(msg, "timeout exceeded"), strings.Contains(msg, "-search.maxQueryDuration"):
			return errorf(http.StatusGatewayTimeout, "counting the export's series did not finish in time; narrow match[] or the window")
		// Every match[] goes into one query, while the export sends each
		// apart: the length limit falls on the count alone, and a narrower
		// selector is often a longer one.
		case resp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(msg, "-search.maxQueryLen"):
			return errorf(http.StatusUnprocessableEntity, "match[] is too long to count the export's series; shorten it, split it over several exports, or narrow the window")
		case resp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(msg, "-search.max"):
			return errorf(http.StatusUnprocessableEntity, "the export reads too much to count its series; narrow match[] or the window")
		default:
			return errorf(http.StatusBadGateway, "counting the export's series failed")
		}
	}
	var answer struct {
		Status    string `json:"status"`
		IsPartial bool   `json:"isPartial"`
		Data      struct {
			Result []struct {
				Value [2]json.RawMessage `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&answer); err != nil {
		if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			return errorf(http.StatusGatewayTimeout, "metrics store did not answer in time")
		}
		return errorf(http.StatusBadGateway, "reading the export's series count: %v", err)
	}
	switch {
	case answer.Status != "success":
		return errorf(http.StatusBadGateway, "metrics store answered status %q", answer.Status)
	case answer.IsPartial:
		return errorf(http.StatusBadGateway, "metrics store answered a partial series count")
	case len(answer.Data.Result) == 0:
		// count over nothing answers no series: the window is empty.
		return nil
	}
	var value string
	if err := json.Unmarshal(answer.Data.Result[0].Value[1], &value); err != nil {
		return errorf(http.StatusBadGateway, "reading the export's series count: %v", err)
	}
	count, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return errorf(http.StatusBadGateway, "reading the export's series count: %v", err)
	}
	if count > float64(limit) {
		return over
	}
	return nil
}

// exportCountQuery counts the series with a sample in the export's window,
// both ends included; a rollup window leaves its start out, hence the
// extra millisecond. stale_samples_over_time is the rollup that keeps
// staleness markers: a series with nothing else in the window is a line of
// the export, and last_over_time would leave it out. Its value does not
// matter, only that every series with a sample has one. union drops a
// series that several match[] select, by its full label set, so the name
// has to be kept. A selector may end in a comment, so each is closed on a
// new line.
func exportCountQuery(req metricsRequest) string {
	window := req.to.UnixMilli() - req.from.UnixMilli() + 1
	rollups := make([]string, 0, len(req.params["match[]"]))
	for _, m := range req.params["match[]"] {
		rollups = append(rollups, fmt.Sprintf("stale_samples_over_time(%s\n[%dms]) keep_metric_names", m, window))
	}
	return "count(union(" + strings.Join(rollups, ",") + "))"
}

// countSeries reads a /api/v1/series answer token by token and counts the
// elements of data, stopping once there are more than limit.
func countSeries(dec *json.Decoder, limit int) (status string, partial bool, count int, err error) {
	if err := expectDelim(dec, '{'); err != nil {
		return "", false, 0, err
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return "", false, 0, err
		}
		switch tok {
		case "status":
			err = dec.Decode(&status)
		case "isPartial":
			err = dec.Decode(&partial)
		case "data":
			if err = expectDelim(dec, '['); err != nil {
				return "", false, 0, err
			}
			for dec.More() {
				if count++; count > limit {
					return status, partial, count, nil
				}
				if err = skipValue(dec); err != nil {
					return "", false, 0, err
				}
			}
			err = expectDelim(dec, ']')
		default:
			err = skipValue(dec)
		}
		if err != nil {
			return "", false, 0, err
		}
	}
	return status, partial, count, expectDelim(dec, '}')
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok != want {
		return fmt.Errorf("expected %v, got %v", want, tok)
	}
	return nil
}

// skipValue reads one JSON value without keeping it.
func skipValue(dec *json.Decoder) error {
	depth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return nil
		}
	}
}

// readErrorMessage takes the error of a Prometheus API answer, or its
// first bytes when it is not one.
func readErrorMessage(body io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(body, 64<<10))
	var answer struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &answer) == nil && answer.Error != "" {
		return answer.Error
	}
	return strings.TrimSpace(string(raw))
}

// lineCap fails the write that would start line left+1, so an export that
// grew past the cap after checkExportSeries counted it is cut, not sent
// in full.
type lineCap struct {
	w    io.Writer
	left int
	// open is set inside a line, after its first byte.
	open bool
}

func (c *lineCap) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		if !c.open {
			if c.left == 0 {
				return n, errSeriesCap
			}
			c.left--
			c.open = true
		}
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk, c.open = p[:i+1], false
		}
		m, err := c.w.Write(chunk)
		n += m
		if err != nil {
			return n, err
		}
		p = p[len(chunk):]
	}
	return n, nil
}

func (s *Server) applicationKind(plural string) (string, *HTTPError) {
	kind, err := s.kinds.Kind(plural)
	if err != nil {
		slog.Error("mapping application plural to kind", "plural", plural, "error", err)
		return "", errorf(http.StatusServiceUnavailable, "cannot resolve the application kind")
	}
	if kind == "" {
		return "", errorf(http.StatusNotFound, "unknown application resource %q", plural)
	}
	return kind, nil
}

// applicationStreamFilter selects the streams Fluent Bit labels with the
// pod's lineage. vlselect ANDs each extra_stream_filters value into the
// query and every subquery (Query.AddExtraFilters in lib/logstorage), so
// it narrows the namespace filter sent next to it.
func applicationStreamFilter(kind, name string) string {
	return "{apps_cozystack_io_application_kind=" + strconv.Quote(kind) + ",apps_cozystack_io_application_name=" + strconv.Quote(name) + "}"
}

// post sends params as a form with only the given headers, so nothing the
// client sent reaches the store, and tells an unreachable store (502) from
// one that missed its deadline or, for a tail, its idle timeout (504).
func (s *Server) post(ctx context.Context, r *http.Request, target string, params url.Values, what string, header http.Header) (*http.Response, *HTTPError) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(params.Encode()))
	if err != nil {
		return nil, errorf(http.StatusInternalServerError, "building upstream request: %v", err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	switch {
	case err == nil:
		return resp, nil
	case r.Context().Err() != nil:
		return nil, errorf(http.StatusBadGateway, "client went away")
	case errors.Is(context.Cause(ctx), context.DeadlineExceeded):
		return nil, errorf(http.StatusGatewayTimeout, "%s did not answer in time", what)
	default:
		slog.Warn(what+" unreachable", "url", target, "error", err)
		herr := errorf(http.StatusBadGateway, "%s unreachable", what)
		var dns *net.DNSError
		herr.noSuchHost = errors.As(err, &dns) && dns.IsNotFound
		return nil, herr
	}
}

// concurrencyRetryAfter is a hint only: a slot frees when another request
// of the user ends, which the proxy cannot predict, and one second keeps
// a polling client from retrying in a tight loop.
const concurrencyRetryAfter = "1"

func tooManyConcurrent(w http.ResponseWriter) *HTTPError {
	w.Header().Set("Retry-After", concurrencyRetryAfter)
	return errorf(http.StatusTooManyRequests, "too many concurrent requests")
}

// readForm reads the whole body under the request timeout, so a client
// that sends it slowly holds its slot only that long. ParseForm leaves the
// body of a GET or of a POST that is not a form unread, and net/http
// drains a leftover body with no deadline once the headers go out, so the
// rest is read here as well; draining rather than refusing a declared
// body keeps any client that sends one working. Once the body is read the
// deadline is lifted: the server's background read would take a later
// expiry for a client that went away and cancel a tail. After a failed
// read it stays, so the server's drain of the unread body is bounded too.
func (s *Server) readForm(w http.ResponseWriter, r *http.Request) *HTTPError {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	rc := http.NewResponseController(w)
	if s.cfg.RequestTimeout > 0 {
		_ = rc.SetReadDeadline(time.Now().Add(s.cfg.RequestTimeout))
	}
	err := r.ParseForm()
	if err == nil {
		_, err = io.Copy(io.Discard, r.Body)
	}
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return errorf(http.StatusRequestEntityTooLarge, "request body larger than %d bytes", tooLarge.Limit)
	case err == nil:
		_ = rc.SetReadDeadline(time.Time{})
		if rec, ok := w.(*statusRecorder); ok {
			rec.bodyRead = true
		}
		return nil
	case errors.Is(err, os.ErrDeadlineExceeded):
		return errorf(http.StatusRequestTimeout, "request body not received within %s", s.cfg.RequestTimeout)
	default:
		return errorf(http.StatusBadRequest, "invalid form: %v", err)
	}
}

func (s *Server) authorize(r *http.Request, route Route) (string, *HTTPError) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", errorf(http.StatusUnauthorized, "missing bearer token")
	}
	// The kube client sets no timeout of its own, and net/http cancels
	// r.Context on a dropped client only once the body is read, so a
	// stalled review would otherwise outlive every other limit.
	ctx := r.Context()
	if s.cfg.RequestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.cfg.RequestTimeout)
		defer cancel()
	}
	user, err := s.auth.Authenticate(ctx, strings.TrimSpace(token))
	if errors.Is(err, ErrUnauthenticated) {
		return "", errorf(http.StatusUnauthorized, "invalid bearer token")
	}
	if err != nil {
		slog.Error("token review failed", "error", err)
		return "", errorf(http.StatusServiceUnavailable, "authentication unavailable")
	}
	for _, attrs := range route.Reviews() {
		allowed, err := s.auth.Authorize(ctx, user, attrs)
		if err != nil {
			slog.Error("subject access review failed", "error", err)
			return "", errorf(http.StatusServiceUnavailable, "authorization unavailable")
		}
		if !allowed {
			return "", errorf(http.StatusForbidden, "forbidden")
		}
	}
	return user.Username, nil
}

// streamLines flushes after every line so a live tail reaches the browser
// as it happens; each line pushes back idle, which cancels the upstream
// stream once no line has arrived for the idle timeout.
func (s *Server) streamLines(w http.ResponseWriter, rc *http.ResponseController, body io.Reader, idle *time.Timer, arm func()) {
	rd := bufio.NewReaderSize(body, tailChunkBytes)
	for {
		chunk, err := rd.ReadSlice('\n')
		if len(chunk) > 0 {
			if idle != nil {
				idle.Reset(s.cfg.TailIdleTimeout)
			}
			arm()
			if _, werr := w.Write(chunk); werr != nil {
				return
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if ferr := rc.Flush(); ferr != nil {
				return
			}
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return
		}
	}
}

// storeError tells a namespace without a store (409, so a client can show
// that the project has to create one) from a lookup that failed (503).
func storeError(namespace, signal string, err error) *HTTPError {
	if errors.Is(err, ErrNoStore) {
		return errorf(http.StatusConflict, "%s", ErrNoStore)
	}
	slog.Error("resolving "+signal+" store", "namespace", namespace, "error", err)
	return errorf(http.StatusServiceUnavailable, "cannot resolve the %s store", signal)
}
