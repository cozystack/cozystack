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

package gpu

// MaxVMIUnits bounds the GPUs that the className entries of one VM or worker
// pool hold together. It is an implementation safety limit, not a class
// capacity or tenant budget.
const MaxVMIUnits = 1024

const (
	// QuotaKeyDomain is the domain of every GPU budget key in a tenant's
	// resourceQuotas, after DRA's <class>.deviceclass.resource.k8s.io/devices.
	QuotaKeyDomain = "gpuclass.cozystack.io"
	// QuotaKeyTotal is the budget over every class; a class's own key is
	// model.ClassQuotaKey.
	QuotaKeyTotal = QuotaKeyDomain + "/devices"
)
