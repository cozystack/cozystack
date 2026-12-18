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
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// MetricsLimits bound the window, resolution and timeout a metrics request
// asks vmselect for. Windows and offsets inside the expression are not
// limited here: they cannot read past the store's retention, vmselect caps
// the series and samples one query may touch, and MaxTimeout bounds the
// work of rollups over long overlapping windows.
type MetricsLimits struct {
	MaxRange   time.Duration
	MaxPoints  int
	MaxTimeout time.Duration
	// MaxExportSeries bounds the series one export may return: unlike a
	// query, an export sends every raw sample of every series it matches.
	MaxExportSeries int
}

// exportEndpoint streams raw samples as JSON lines, one series per line.
const exportEndpoint = "api/v1/export"

// MetricsConfig names the vmselect stores and the retention that decides
// between them.
type MetricsConfig struct {
	RootTenant string
	// TenantStores reads a namespace's metrics from the stores of the tenant
	// its monitoring label names, as for logs; unset, every namespace is
	// read from the root tenant's stores. It must match where the cluster
	// vmagent writes: a tenant's series are in its own stores only when
	// they are routed there.
	TenantStores       bool
	ShortTermStore     string
	LongTermStore      string
	ShortTermRetention time.Duration
	Limits             MetricsLimits
	App                AppScopeLimits
	// PlatformNamespacePrefix names the namespaces whose exporters may
	// attribute a series to another namespace; empty trusts none.
	PlatformNamespacePrefix string
	// UpstreamURL maps the namespace of a tenant and the name of one of its
	// stores to the Prometheus API base URL, without a trailing slash; nil
	// means the in-cluster vmselect Service.
	UpstreamURL func(tenant, store string) string
}

// metricsStore is one vmselect: the tenant namespace it runs in and its
// VMCluster name.
type metricsStore struct {
	tenant, name string
}

func (c MetricsConfig) url(s metricsStore) string { return c.UpstreamURL(s.tenant, s.name) }

// store picks the short-term store when everything from start on is still
// within its retention, so a live graph never waits on the downsampled one.
// Every tenant's stores are taken to share the root tenant's names and
// short-term retention.
func (c MetricsConfig) store(start, now time.Time) string {
	if now.Sub(start) <= c.ShortTermRetention {
		return c.ShortTermStore
	}
	return c.LongTermStore
}

// maxMetricsMatchers bounds match[]: vmselect runs one index search per
// matcher and has no cap of its own.
const maxMetricsMatchers = 20

// labelsDefaultWindow is vmselect's own default for the label and series
// APIs (defaultStep in app/vmselect/prometheus); the proxy sends it
// explicitly so the store choice and the range check see the same window.
const labelsDefaultWindow = 5 * time.Minute

var labelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

type metricsRequest struct {
	path   string
	params url.Values
	// start is the earliest instant the request reads, for the store choice;
	// zero when that is unknown, which picks the long-term store.
	start time.Time
	// from and to are the window the query is evaluated over, without the
	// lookback of its expression.
	from, to time.Time
	// last is the latest instant the request reads, past to by a negative
	// offset; zero when that is unknown.
	last time.Time
	// scopedMatch is set when match[] holds the scope, not client matchers.
	scopedMatch bool
}

// setScope replaces the namespace scope with the given selectors, which
// vmselect ORs.
func (req *metricsRequest) setScope(selectors []string) {
	req.params["extra_filters[]"] = selectors
	if req.scopedMatch {
		req.params["match[]"] = selectors
	}
}

// namespaceSelector quotes ns the way MetricsQL unquotes a label value
// (strconv.Unquote in metricsql's extractStringValue).
func namespaceSelector(ns string) string {
	return "{namespace=" + strconv.Quote(ns) + "}"
}

// namespaceScope selects the series of namespace ns. Besides its own, it
// takes the series an exporter in a platform namespace attributes to ns:
// vmagent sets namespace to the scraped target's and, without honorLabels,
// moves the exporter's own namespace label to exported_namespace. Any pod
// can write that label, so it is trusted only where the platform's vmagent
// set namespace to one with the platform prefix, in which tenants cannot run
// pods or scrape objects. Series remote-written from a tenant's nested
// cluster carry whatever namespace that cluster chose, so they are outside
// this guarantee for both values alike.
func (c MetricsConfig) namespaceScope(ns string) []string {
	scope := []string{namespaceSelector(ns)}
	if exporter := c.exporterMatchers(ns); exporter != "" {
		scope = append(scope, "{"+exporter+"}")
	}
	return scope
}

// exporterMatchers selects, without braces, the series a platform exporter
// attributes to ns; "" when no namespace is trusted as a platform one.
func (c MetricsConfig) exporterMatchers(ns string) string {
	if c.PlatformNamespacePrefix == "" {
		return ""
	}
	// MetricsQL anchors =~ at both ends.
	platform := strconv.Quote(regexp.QuoteMeta(c.PlatformNamespacePrefix) + ".*")
	return "namespace=~" + platform + ",exported_namespace=" + strconv.Quote(ns)
}

// BuildMetricsParams rebuilds the upstream parameters from an allowlist and
// sends scope as the only extra_filters[] values. vmselect ORs repeated
// extra_filters, so a client value would widen the scope; it ANDs each into
// every selector of the query and every match[], which is what lets the
// query pass through unparsed.
func BuildMetricsParams(endpoint string, in url.Values, scope []string, now time.Time, lim MetricsLimits) (metricsRequest, *HTTPError) {
	req := metricsRequest{path: endpoint, params: url.Values{}}
	if len(scope) == 0 {
		return req, errorf(http.StatusInternalServerError, "no metrics scope")
	}
	out := req.params
	out["extra_filters[]"] = slices.Clone(scope)
	timeout := lim.MaxTimeout
	if v := in.Get("timeout"); v != "" {
		d, herr := parseMetricsDuration("timeout", v)
		if herr != nil {
			return req, herr
		}
		timeout = min(d, lim.MaxTimeout)
	}
	out.Set("timeout", formatSeconds(timeout))

	switch endpoint {
	case "api/v1/query":
		if herr := copyQuery(out, in); herr != nil {
			return req, herr
		}
		at := now
		if v := in.Get("time"); v != "" {
			t, herr := parseMetricsTime("time", v)
			if herr != nil {
				return req, herr
			}
			at = t
		}
		// The default is forwarded too: the application lookup is sized
		// for at, and vmselect's own clock reads later, by as long as the
		// lookups took.
		out.Set("time", formatTime(at))
		step := instantDefaultStep
		if v := in.Get("step"); v != "" {
			var herr *HTTPError
			if step, herr = parseStep(v, lim); herr != nil {
				return req, herr
			}
			out.Set("step", formatSeconds(step))
		}
		// vmselect evaluates an instant query whose time is within the
		// latency offset of its own clock at that clock minus the offset
		// (queryOffset in prometheus.go), so the evaluation instant lies in
		// (time-2*offset, time]; the earlier end needs no clock to agree.
		req.start = queryStart(out.Get("query"), at.Add(-2*latencyOffset), step)
		req.from, req.to = at, at
		if ahead, ok := queryLookahead(out.Get("query"), step); ok {
			req.last = at.Add(ahead)
		}
		return req, nil

	case "api/v1/query_range":
		if herr := copyQuery(out, in); herr != nil {
			return req, herr
		}
		for _, k := range []string{"start", "end", "step"} {
			if in.Get(k) == "" {
				return req, errorf(http.StatusBadRequest, "%s is required", k)
			}
		}
		start, end, herr := metricsWindow(in, now, lim)
		if herr != nil {
			return req, herr
		}
		step, herr := parseStep(in.Get("step"), lim)
		if herr != nil {
			return req, herr
		}
		if points := end.Sub(start)/step + 1; points > time.Duration(lim.MaxPoints) {
			return req, errorf(http.StatusUnprocessableEntity, "%d points per series exceed the limit of %d; raise step", points, lim.MaxPoints)
		}
		req.start = queryStart(out.Get("query"), start, step)
		req.from, req.to = start, end
		// vmselect rounds end up to a whole step (AdjustStartEnd).
		if ahead, ok := queryLookahead(out.Get("query"), step); ok {
			req.last = end.Add(step + ahead)
		}
		out.Set("start", formatTime(start))
		out.Set("end", formatTime(end))
		out.Set("step", formatSeconds(step))
		return req, nil
	}

	name, isLabelValues := strings.CutPrefix(endpoint, "api/v1/label/")
	if isLabelValues {
		var ok bool
		if name, ok = strings.CutSuffix(name, "/values"); !ok || strings.Contains(name, "/") {
			return req, errorf(http.StatusNotFound, "not found")
		}
		if !labelName.MatchString(name) {
			return req, errorf(http.StatusBadRequest, "invalid label name %q", name)
		}
	} else if endpoint != "api/v1/series" && endpoint != "api/v1/labels" && endpoint != exportEndpoint {
		return req, errorf(http.StatusNotFound, "not found")
	}
	// Without start vmselect exports from the beginning of time; the
	// labels default of five minutes would silently return a sliver.
	if endpoint == exportEndpoint && in.Get("start") == "" {
		return req, errorf(http.StatusBadRequest, "start is required")
	}
	start, end, herr := metricsWindow(in, now, lim)
	if herr != nil {
		return req, herr
	}
	req.start, req.from, req.to, req.last = start, start, end, end
	out.Set("start", formatTime(start))
	out.Set("end", formatTime(end))

	matchers := in["match[]"]
	if len(matchers) > maxMetricsMatchers {
		return req, errorf(http.StatusUnprocessableEntity, "at most %d match[] are allowed", maxMetricsMatchers)
	}
	for _, m := range matchers {
		if m == "" {
			return req, errorf(http.StatusBadRequest, "empty match[]")
		}
		out.Add("match[]", m)
	}
	if len(matchers) == 0 {
		if endpoint == "api/v1/series" || endpoint == exportEndpoint {
			return req, errorf(http.StatusBadRequest, "match[] is required")
		}
		// vmselect started with -search.ignoreExtraFiltersAtLabelsAPI drops
		// extra_filters[] on the label APIs unless a match[] is present
		// (getCommonParamsInternal), so the scope is repeated here. Where both
		// are sent, vmselect ANDs every match[] with every extra_filters[];
		// a cross pair is narrower than one of its halves, so the union is
		// still the scope.
		out["match[]"] = slices.Clone(scope)
		req.scopedMatch = true
	}
	return req, nil
}

func copyQuery(out, in url.Values) *HTTPError {
	q := in.Get("query")
	if q == "" {
		return errorf(http.StatusBadRequest, "query is required")
	}
	out.Set("query", q)
	return nil
}

// metricsWindow reads start and end with vmselect's label API defaults:
// end is now and start is five minutes before end.
func metricsWindow(in url.Values, now time.Time, lim MetricsLimits) (time.Time, time.Time, *HTTPError) {
	end := now
	if v := in.Get("end"); v != "" {
		t, herr := parseMetricsTime("end", v)
		if herr != nil {
			return time.Time{}, time.Time{}, herr
		}
		end = t
	}
	start := end.Add(-labelsDefaultWindow)
	if v := in.Get("start"); v != "" {
		t, herr := parseMetricsTime("start", v)
		if herr != nil {
			return time.Time{}, time.Time{}, herr
		}
		start = t
	}
	if start.After(end) {
		return time.Time{}, time.Time{}, errorf(http.StatusBadRequest, "start is after end")
	}
	if end.Sub(start) > lim.MaxRange {
		return time.Time{}, time.Time{}, errorf(http.StatusUnprocessableEntity, "range %s exceeds the limit of %s", end.Sub(start), lim.MaxRange)
	}
	return start, end, nil
}

// parseStep refuses a step above the range limit: vmselect aligns the
// window outward to whole steps, and an implicit rollup window is one step,
// so a huge step reads far more than the range it was sent with.
func parseStep(v string, lim MetricsLimits) (time.Duration, *HTTPError) {
	step, herr := parseMetricsDuration("step", v)
	if herr != nil {
		return 0, herr
	}
	if step > lim.MaxRange {
		return 0, errorf(http.StatusUnprocessableEntity, "step %s exceeds the limit of %s", step, lim.MaxRange)
	}
	return step, nil
}

// maxMetricsDuration is vmselect's own bound on step and timeout
// (maxDurationMsecs in lib/httputil); it also keeps the rounding below
// from overflowing.
const maxMetricsDuration = 100 * 365 * 24 * time.Hour

// parseMetricsDuration takes Prometheus float seconds or a duration such as
// 1m30s. vmselect works in whole milliseconds and refuses anything shorter;
// the value is rounded up to the millisecond so the limits are checked
// against what vmselect will use, not against a fraction it drops.
func parseMetricsDuration(key, v string) (time.Duration, *HTTPError) {
	d, err := parseDuration(v)
	if err != nil || d < time.Millisecond || d > maxMetricsDuration {
		return 0, errorf(http.StatusBadRequest, "invalid %s %q", key, v)
	}
	return (d + time.Millisecond - 1).Truncate(time.Millisecond), nil
}

// parseMetricsTime takes the two forms the Prometheus API defines: float
// unix seconds and RFC3339. vmselect would also guess milliseconds from the
// digit count and accept relative times; a guessed unit silently moves the
// window, so those are refused. The result is cut to the millisecond, as
// formatTime sends it, so the limits see the window vmselect will use.
func parseMetricsTime(key, v string) (time.Time, *HTTPError) {
	if sec, frac, ok := strings.Cut(v, "."); isDigits(sec) && (!ok || isDigits(frac)) {
		if len(sec) > 10 {
			return time.Time{}, errorf(http.StatusBadRequest, "invalid %s %q: not unix seconds", key, v)
		}
		secs, _ := strconv.ParseInt(sec, 10, 64)
		var nanos int64
		if ok {
			nanos, _ = strconv.ParseInt((frac + "000000000")[:9], 10, 64)
		}
		return metricsTimeInRange(key, v, time.Unix(secs, nanos))
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, errorf(http.StatusBadRequest, "invalid %s %q", key, v)
	}
	return metricsTimeInRange(key, v, t)
}

// maxMetricsTime is the last instant vmselect can read: it takes an
// RFC3339 time through time.UnixNano (timeutil.ParseTimeAt).
var maxMetricsTime = time.Unix(0, math.MaxInt64)

func metricsTimeInRange(key, v string, t time.Time) (time.Time, *HTTPError) {
	if t.Before(time.Unix(0, 0)) || !t.Before(maxMetricsTime) {
		return time.Time{}, errorf(http.StatusBadRequest, "invalid %s %q: outside 1970..2262", key, v)
	}
	return time.UnixMilli(t.UnixMilli()).UTC(), nil
}

// formatTime writes RFC3339 with milliseconds. vmselect reads a number
// without "-" as a unix time whose unit it guesses from its size
// (timeutil.getUnixTimestampNanoseconds): "1000000.000" is taken as
// 1000000000 seconds, and anything past 2038 in milliseconds as
// microseconds. A dated form never reaches that guess.
func formatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// formatSeconds writes a whole-millisecond duration so that vmselect reads
// back exactly those milliseconds. vmselect multiplies the float seconds
// by 1e3 and truncates (httputil.GetDuration), so "1.001" arrives as
// 1000ms; where the shortest form truncates low, half a millisecond more
// lands the truncation on the intended value without reaching the next.
func formatSeconds(d time.Duration) string {
	ms := d.Milliseconds()
	s := strconv.FormatFloat(float64(ms)/1000, 'f', -1, 64)
	if secs, _ := strconv.ParseFloat(s, 64); int64(secs*1e3) != ms {
		s = fmt.Sprintf("%d.%03d5", ms/1000, ms%1000)
	}
	return s
}
