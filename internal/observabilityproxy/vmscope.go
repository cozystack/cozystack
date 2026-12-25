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
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/VictoriaMetrics/metricsql"
)

// vmSeriesPrefix starts the name of every series KubeVirt exports about a
// running VM. The root tenant's stores keep them for every tenant namespace
// (platformSeries in packages/system/monitoring-agents/values.yaml), so a
// namespace whose tenant has no store of its own can still read them.
const vmSeriesPrefix = "kubevirt_vmi_"

// vmScope selects the VM series of namespace ns. virt-handler is scraped
// with honorLabels, so their namespace is the VM's and the exporter branch
// of namespaceScope is not needed.
func vmScope(ns string) []string {
	return []string{"{namespace=" + strconv.Quote(ns) + ",__name__=~" + strconv.Quote(regexp.QuoteMeta(vmSeriesPrefix)+".+") + "}"}
}

// maxSelectorLen is vmselect's default -search.maxQueryLen, which cozystack
// does not set. It also bounds the parser's recursion, and match[], which
// vmselect does not limit.
const maxSelectorLen = 16 << 10

// asksOnlyForVMs reports whether every selector of the request names a VM
// series. It isolates nothing, vmScope does: it tells a request the root
// tenant's stores can answer from one they would answer with an empty
// result, or a wrong one such as count(up) or vector(0). Anything it
// cannot tell is not a VM request, and neither is a label request without
// match[], which holds the unnamed namespace scope then.
func (req *metricsRequest) asksOnlyForVMs() (bool, *HTTPError) {
	exprs := slices.Concat(req.params["query"], req.params["match[]"])
	for _, e := range exprs {
		if len(e) > maxSelectorLen {
			return false, errorf(http.StatusUnprocessableEntity, "a query or match[] of %d bytes exceeds the limit of %d", len(e), maxSelectorLen)
		}
	}
	for _, e := range exprs {
		if !selectsOnlyVMs(e) {
			return false, nil
		}
	}
	return len(exprs) > 0, nil
}

func selectsOnlyVMs(query string) bool {
	if expandsTemplates(query) {
		return false
	}
	expr, err := metricsql.Parse(query)
	if err != nil {
		return false
	}
	selectors, ok := 0, true
	metricsql.VisitAll(expr, func(e metricsql.Expr) {
		if m, isSelector := e.(*metricsql.MetricExpr); isSelector {
			selectors++
			ok = ok && namesVMSeries(m)
		}
	})
	return ok && selectors > 0
}

// namesVMSeries reports whether every or-branch of the selector has a VM
// series as its exact name.
func namesVMSeries(m *metricsql.MetricExpr) bool {
	for _, branch := range m.LabelFilterss {
		named := false
		for _, f := range branch {
			if f.Label != "__name__" {
				continue
			}
			if f.IsNegative || f.IsRegexp || !strings.HasPrefix(f.Value, vmSeriesPrefix) {
				return false
			}
			named = true
		}
		if !named {
			return false
		}
	}
	return len(m.LabelFilterss) > 0
}

// expandsTemplates reports a query metricsql.Parse may take exponential
// time and memory on: a WITH template, or a built-in one that uses an
// argument twice, doubles at each level of nesting, and twenty levels fit
// in about a hundred bytes. A backslash or a comment outside a string can
// hide either from the scan.
func expandsTemplates(query string) bool {
	if unscannableOutsideString(query) {
		return true
	}
	lower := strings.ToLower(blankStrings(query))
	return hasKeyword(lower, "with") || hasKeyword(lower, "ru") || hasKeyword(lower, "ttf")
}

// blankStrings empties the string literals of a query, so that a VM named
// web-with-db is not taken for a template. Strings end as in
// unscannableOutsideString.
func blankStrings(query string) string {
	var out strings.Builder
	var quote byte
	for i := 0; i < len(query); i++ {
		c := query[i]
		switch {
		case quote == 0:
			if c == '"' || c == '\'' || c == '`' {
				quote = c
			}
			out.WriteByte(c)
		case c == '\\':
			i++
		case c == quote:
			quote = 0
			out.WriteByte(c)
		}
	}
	return out.String()
}
