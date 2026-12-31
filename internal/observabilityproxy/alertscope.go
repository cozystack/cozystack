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

import "strconv"

// managedServicesGroup is the rule group whose alerts the alerts root
// serves (packages/system/monitoring-agents/alerts/managed-services.yaml).
const managedServicesGroup = "managed-services"

// alertScope selects the state vmalert writes of that group's alerts for
// namespace ns. The other platform alerts that name the namespace are for
// the operators of the cluster. Alerts evaluated by the VMAlert of a tenant
// are in its own store and are read on the metrics root.
func alertScope(ns string) []string {
	return []string{`{__name__=~"ALERTS|ALERTS_FOR_STATE",alertgroup=` + strconv.Quote(managedServicesGroup) + ",namespace=" + strconv.Quote(ns) + "}"}
}
