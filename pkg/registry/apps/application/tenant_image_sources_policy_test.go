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

package application

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"sigs.k8s.io/yaml"
)

const tenantImageSourcesPolicyPath = "../../../../packages/system/cozystack-policies/templates/tenant-image-sources-policy.yaml"

func TestTenantImageSourcesPolicy_Binding(t *testing.T) {
	policy, binding := loadPolicy(t, tenantImageSourcesPolicyPath)
	if binding.Spec.PolicyName != policy.Name {
		t.Errorf("binding names policy %q, want %q", binding.Spec.PolicyName, policy.Name)
	}
	if !slices.Equal(binding.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Errorf("binding validationActions = %v, want [Deny]", binding.Spec.ValidationActions)
	}
	if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy must be Fail")
	}
	var resources []string
	for _, rule := range policy.Spec.MatchConstraints.ResourceRules {
		if !slices.Equal(rule.Operations, []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update}) {
			t.Errorf("operations of %v = %v, want CREATE and UPDATE", rule.Resources, rule.Operations)
		}
		for _, resource := range rule.Resources {
			resources = append(resources, rule.APIGroups[0]+"/"+resource)
		}
	}
	slices.Sort(resources)
	want := []string{
		"/persistentvolumeclaims",
		"cdi.kubevirt.io/dataimportcrons", "cdi.kubevirt.io/datavolumes", "cdi.kubevirt.io/volumeimportsources",
		"kubevirt.io/virtualmachineinstancereplicasets", "kubevirt.io/virtualmachineinstances", "kubevirt.io/virtualmachines",
		"pool.kubevirt.io/virtualmachinepools",
	}
	if !slices.Equal(resources, want) {
		t.Errorf("resources = %v, want %v", resources, want)
	}

	if binding.Spec.MatchResources == nil || binding.Spec.MatchResources.NamespaceSelector == nil {
		t.Fatal("binding must select tenant namespaces")
	}
	selector, err := metav1.LabelSelectorAsSelector(binding.Spec.MatchResources.NamespaceSelector)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		labels labels.Set
		want   bool
	}{
		{name: "tenant-root", labels: labels.Set{"platform.cozystack.io/no-delete": "true", "namespace.cozystack.io/host": "example.org", "namespace.cozystack.io/vgpu": "false"}, want: true},
		{name: "nested tenant", labels: labels.Set{"tenant.cozystack.io/tenant-root": "", "tenant.cozystack.io/tenant-foo": "", "namespace.cozystack.io/host": "foo.example.org"}, want: true},
		{name: "platform namespace", labels: labels.Set{"kubernetes.io/metadata.name": "cozy-public"}},
	} {
		if got := selector.Matches(tc.labels); got != tc.want {
			t.Errorf("%s: selected = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func imageObject(t *testing.T, doc string) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(doc), &obj.Object); err != nil {
		t.Fatal(err)
	}
	return obj
}

const (
	httpSource      = `{http: {url: "https://example.org/disk.img"}}`
	registrySource  = `{registry: {url: "docker://registry.example.org/x", pullMethod: node}}`
	registrySource2 = `{registry: {url: "docker://registry.example.org/y", pullMethod: node}}`
	dvVolume        = `{name: d, dataVolume: {name: d}}`
	hotplugVolume   = `{name: h, persistentVolumeClaim: {claimName: h, hotpluggable: true}}`
	noFirmware      = ``
	kernelArgsOnly  = `, firmware: {kernelBoot: {kernelArgs: console=ttyS0}}`
	efiFirmware     = `, firmware: {bootloader: {efi: {}}}`

	vddkSource      = `{vddk: {url: "https://vcenter.example.org", uuid: u, backingFile: "[ds] vm/vm.vmdk", thumbprint: t, secretRef: s, initImageURL: registry.example.org/vddk}}`
	vddkSource2     = `{vddk: {url: "https://vcenter.example.org", uuid: u, backingFile: "[ds] vm/vm.vmdk", thumbprint: t, secretRef: s, initImageURL: registry.example.org/vddk2}}`
	vddkNoInitImage = `{vddk: {url: "https://vcenter.example.org", uuid: u, backingFile: "[ds] vm/vm.vmdk", thumbprint: t, secretRef: s}}`

	sourceRefDataVolume = `{apiVersion: cdi.kubevirt.io/v1beta1, kind: DataVolume, metadata: {name: d, namespace: tenant-test}, spec: {sourceRef: {kind: DataSource, name: golden}}}`
)

const (
	registryImportAnnotations = `{cdi.kubevirt.io/storage.import.source: registry, cdi.kubevirt.io/storage.import.endpoint: "docker://registry.example.org/x", cdi.kubevirt.io/storage.import.registryImportMethod: node}`
	httpImportAnnotations     = `{cdi.kubevirt.io/storage.import.source: http, cdi.kubevirt.io/storage.import.endpoint: "https://example.org/disk.img"}`
	vddkInitAnnotation        = `{cdi.kubevirt.io/storage.pod.vddk.initimageurl: registry.example.org/vddk}`
)

func claim(annotations string) string {
	meta := `{name: c, namespace: tenant-test}`
	if annotations != "" {
		meta = `{name: c, namespace: tenant-test, annotations: ` + annotations + `}`
	}
	return `{apiVersion: v1, kind: PersistentVolumeClaim, metadata: ` + meta + `, spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}}`
}

func annotatedDataVolume(annotations, source string) string {
	return `{apiVersion: cdi.kubevirt.io/v1beta1, kind: DataVolume, metadata: {name: d, namespace: tenant-test, annotations: ` + annotations + `}, spec: {source: ` + source + `}}`
}

func annotatedTemplate(annotations, source string) string {
	return `{metadata: {name: d, annotations: ` + annotations + `}, spec: {source: ` + source + `}}`
}

// templatelessVM is a VM as vm-instance renders it, with no dataVolumeTemplates key.
func templatelessVM(spec string) string {
	return `{apiVersion: kubevirt.io/v1, kind: VirtualMachine, metadata: {name: v, namespace: tenant-test}, spec: {template: {spec: ` + spec + `}}}`
}

func containerDisk(image string) string { return `{name: c, containerDisk: {image: ` + image + `}}` }

func kernelBoot(image string) string {
	return `, firmware: {kernelBoot: {container: {image: ` + image + `}}}`
}

func volumes(v ...string) string { return strings.Join(v, ", ") }

func vmiSpec(vols, firmware string) string {
	return `{domain: {devices: {}` + firmware + `}, volumes: [` + vols + `]}`
}

func dvTemplate(source string) string { return `{metadata: {name: d}, spec: {source: ` + source + `}}` }

func dataVolume(kind, source string) string {
	return fmt.Sprintf(`{apiVersion: cdi.kubevirt.io/v1beta1, kind: %s, metadata: {name: d, namespace: tenant-test}, spec: {source: %s}}`, kind, source)
}

func dataImportCron(template string) string {
	return `{apiVersion: cdi.kubevirt.io/v1beta1, kind: DataImportCron, metadata: {name: c, namespace: tenant-test}, spec: {schedule: "0 * * * *", managedDataSource: c, template: ` + template + `}}`
}

func virtualMachine(templates, spec string) string {
	return `{apiVersion: kubevirt.io/v1, kind: VirtualMachine, metadata: {name: v, namespace: tenant-test}, spec: {dataVolumeTemplates: [` + templates + `], template: {spec: ` + spec + `}}}`
}

func virtualMachineInstance(spec string) string {
	return `{apiVersion: kubevirt.io/v1, kind: VirtualMachineInstance, metadata: {name: i, namespace: tenant-test}, spec: ` + spec + `}`
}

func replicaSet(template string) string {
	return `{apiVersion: kubevirt.io/v1, kind: VirtualMachineInstanceReplicaSet, metadata: {name: r, namespace: tenant-test}, spec: {replicas: 1, template: ` + template + `}}`
}

func virtualMachinePool(replicas, vmTemplate string) string {
	return `{apiVersion: pool.kubevirt.io/v1beta1, kind: VirtualMachinePool, metadata: {name: p, namespace: tenant-test}, spec: {replicas: ` + replicas + `, virtualMachineTemplate: ` + vmTemplate + `}}`
}

func poolTemplate(templates, spec string) string {
	return `{spec: {dataVolumeTemplates: [` + templates + `], template: {spec: ` + spec + `}}}`
}

var (
	dataVolumeKind     = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolume"}
	importSourceKind   = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "VolumeImportSource"}
	dataImportCronKind = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataImportCron"}
	virtualMachineKnd  = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"}
	vmiKind            = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance"}
	replicaSetKind     = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstanceReplicaSet"}
	vmPoolKind         = schema.GroupVersionKind{Group: "pool.kubevirt.io", Version: "v1beta1", Kind: "VirtualMachinePool"}
	pvcKind            = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}
)

type imageWriter struct {
	name   string
	groups []string
}

var (
	flux           = imageWriter{"system:serviceaccount:cozy-fluxcd:flux", []string{"system:serviceaccounts", "system:serviceaccounts:cozy-fluxcd"}}
	tenantSA       = imageWriter{"system:serviceaccount:tenant-test:tenant-test", []string{"system:serviceaccounts", "system:serviceaccounts:tenant-test"}}
	tenantAdmin    = imageWriter{"alice@example.org", []string{"tenant-test-admin"}}
	tenantSuper    = imageWriter{"alice@example.org", []string{"tenant-test-super-admin"}}
	tenantUse      = imageWriter{"alice@example.org", []string{"tenant-test-use"}}
	tenantView     = imageWriter{"alice@example.org", []string{"tenant-test-view"}}
	otherAdmin     = imageWriter{"alice@example.org", []string{"cozy-admin"}}
	tenantOther    = imageWriter{"alice@example.org", []string{"tenant-test-editor"}}
	capk           = imageWriter{"system:serviceaccount:cozy-cluster-api:capk-manager", []string{"system:serviceaccounts", "system:serviceaccounts:cozy-cluster-api"}}
	virtController = imageWriter{"system:serviceaccount:cozy-kubevirt:kubevirt-controller", []string{"system:serviceaccounts", "system:serviceaccounts:cozy-kubevirt"}}
	cdi            = imageWriter{"system:serviceaccount:cozy-kubevirt-cdi:cdi-sa", []string{"system:serviceaccounts", "system:serviceaccounts:cozy-kubevirt-cdi"}}
	masters        = imageWriter{"admin@example.org", []string{"system:masters", "tenant-test-admin"}}
	oidcAdmin      = imageWriter{"admin@example.org", []string{"cozystack-cluster-admin", "tenant-test-admin"}}
)

func TestTenantImageSourcesPolicy_Decisions(t *testing.T) {
	policy, _ := loadPolicy(t, tenantImageSourcesPolicyPath)
	validator := compilePolicy(t, policy)

	cdVM := virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(dvVolume, containerDisk("registry.example.org/x")), noFirmware))
	for _, tc := range []struct {
		name, object, old, refusal string
		writer                     imageWriter
		kind                       schema.GroupVersionKind
	}{
		{name: "Flux applies a containerDisk VM", writer: flux, kind: virtualMachineKnd, object: cdVM, refusal: "VirtualMachine v: a containerDisk volume is refused"},
		{name: "a tenant ServiceAccount writes a containerDisk VM", writer: tenantSA, kind: virtualMachineKnd, object: cdVM, refusal: "a containerDisk volume is refused"},
		{name: "a tenant admin writes a containerDisk VM", writer: tenantAdmin, kind: virtualMachineKnd, object: cdVM, refusal: "a containerDisk volume is refused"},
		{name: "a tenant super-admin writes a containerDisk VM", writer: tenantSuper, kind: virtualMachineKnd, object: cdVM, refusal: "a containerDisk volume is refused"},
		{name: "a tenant use member writes a containerDisk VM", writer: tenantUse, kind: virtualMachineKnd, object: cdVM, refusal: "a containerDisk volume is refused"},
		{name: "a tenant view member writes a containerDisk VM", writer: tenantView, kind: virtualMachineKnd, object: cdVM, refusal: "a containerDisk volume is refused"},
		{name: "an admin group outside the tenants writes a containerDisk VM", writer: otherAdmin, kind: virtualMachineKnd, object: cdVM},
		{name: "a tenant group the tenant chart does not bind writes a containerDisk VM", writer: tenantOther, kind: virtualMachineKnd, object: cdVM},
		{name: "a member of system:masters with a tenant group writes a containerDisk VM", writer: masters, kind: virtualMachineKnd, object: cdVM},
		{name: "an OIDC cluster administrator with a tenant group writes a containerDisk VM", writer: oidcAdmin, kind: virtualMachineKnd, object: cdVM},
		{name: "CAPK writes a worker VM with a registry template", writer: capk, kind: virtualMachineKnd, object: virtualMachine(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware))},
		{name: "virt-controller starts a containerDisk VMI", writer: virtController, kind: vmiKind, object: virtualMachineInstance(vmiSpec(containerDisk("registry.example.org/x"), kernelBoot("registry.example.org/k")))},
		{name: "CDI writes the registry VolumeImportSource of a DataVolume", writer: cdi, kind: importSourceKind, object: dataVolume("VolumeImportSource", registrySource)},

		{name: "a registry DataVolume", writer: flux, kind: dataVolumeKind, object: dataVolume("DataVolume", registrySource), refusal: "DataVolume d: a registry source is refused"},
		{name: "an HTTP DataVolume", writer: flux, kind: dataVolumeKind, object: dataVolume("DataVolume", httpSource)},
		{name: "a DataVolume from a DataSource", writer: flux, kind: dataVolumeKind, object: sourceRefDataVolume},
		{name: "an update that gives a DataVolume from a DataSource a registry source", writer: flux, kind: dataVolumeKind, old: sourceRefDataVolume, object: dataVolume("DataVolume", registrySource), refusal: "a registry source is refused"},
		{name: "an update that leaves a stored registry source alone", writer: flux, kind: dataVolumeKind, old: dataVolume("DataVolume", registrySource), object: strings.Replace(dataVolume("DataVolume", registrySource), "metadata: {name: d,", "metadata: {name: d, annotations: {a: b},", 1)},
		{name: "an update that turns an HTTP source into a registry", writer: flux, kind: dataVolumeKind, old: dataVolume("DataVolume", httpSource), object: dataVolume("DataVolume", registrySource), refusal: "a registry source is refused"},
		{name: "an update that changes a stored registry source", writer: flux, kind: dataVolumeKind, old: dataVolume("DataVolume", registrySource), object: dataVolume("DataVolume", registrySource2), refusal: "a registry source is refused"},
		{name: "a registry VolumeImportSource", writer: flux, kind: importSourceKind, object: dataVolume("VolumeImportSource", registrySource), refusal: "VolumeImportSource d: a registry source is refused"},
		{name: "an update that leaves a VolumeImportSource's registry source alone", writer: flux, kind: importSourceKind, old: dataVolume("VolumeImportSource", registrySource), object: strings.Replace(dataVolume("VolumeImportSource", registrySource), "metadata: {name: d,", "metadata: {name: d, annotations: {a: b},", 1)},
		{name: "a registry DataImportCron", writer: flux, kind: dataImportCronKind, object: dataImportCron(`{spec: {source: ` + registrySource + `}}`), refusal: "DataImportCron c: a registry source is refused"},
		{name: "an update that leaves a DataImportCron's registry source alone", writer: flux, kind: dataImportCronKind, old: dataImportCron(`{spec: {source: ` + registrySource + `}}`), object: strings.Replace(dataImportCron(`{spec: {source: `+registrySource+`}}`), `"0 * * * *"`, `"30 * * * *"`, 1)},
		{name: "an update that changes a DataImportCron's registry source", writer: flux, kind: dataImportCronKind, old: dataImportCron(`{spec: {source: ` + registrySource + `}}`), object: dataImportCron(`{spec: {source: ` + registrySource2 + `}}`), refusal: "a registry source is refused"},
		{name: "a DataImportCron whose template has no spec", writer: flux, kind: dataImportCronKind, object: dataImportCron(`{metadata: {name: t}}`)},
		{name: "a DataImportCron without a template", writer: flux, kind: dataImportCronKind, object: `{apiVersion: cdi.kubevirt.io/v1beta1, kind: DataImportCron, metadata: {name: c, namespace: tenant-test}, spec: {schedule: "0 * * * *", managedDataSource: c}}`},
		{name: "an update that gives a DataImportCron without a template a registry source", writer: flux, kind: dataImportCronKind, old: `{apiVersion: cdi.kubevirt.io/v1beta1, kind: DataImportCron, metadata: {name: c, namespace: tenant-test}, spec: {schedule: "0 * * * *", managedDataSource: c}}`, object: dataImportCron(`{spec: {source: ` + registrySource + `}}`), refusal: "a registry source is refused"},
		{name: "a DataVolume with a VDDK init image", writer: flux, kind: dataVolumeKind, object: dataVolume("DataVolume", vddkSource), refusal: "DataVolume d: a VDDK init image is refused"},
		{name: "a DataVolume from VDDK without an init image", writer: flux, kind: dataVolumeKind, object: dataVolume("DataVolume", vddkNoInitImage)},
		{name: "an update that leaves a stored VDDK init image alone", writer: flux, kind: dataVolumeKind, old: dataVolume("DataVolume", vddkSource), object: strings.Replace(dataVolume("DataVolume", vddkSource), "metadata: {name: d,", "metadata: {name: d, annotations: {a: b},", 1)},
		{name: "an update that changes a stored VDDK init image", writer: flux, kind: dataVolumeKind, old: dataVolume("DataVolume", vddkSource), object: dataVolume("DataVolume", vddkSource2), refusal: "a VDDK init image is refused"},
		{name: "an update that drops a stored registry source", writer: flux, kind: dataVolumeKind, old: dataVolume("DataVolume", registrySource), object: dataVolume("DataVolume", httpSource)},
		{name: "an update that gives a DataImportCron without a template spec a registry source", writer: flux, kind: dataImportCronKind, old: dataImportCron(`{metadata: {name: t}}`), object: dataImportCron(`{spec: {source: ` + registrySource + `}}`), refusal: "a registry source is refused"},

		{name: "a VM with a registry template", writer: flux, kind: virtualMachineKnd, object: virtualMachine(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), refusal: "VirtualMachine v: a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "a VM with an HTTP template", writer: flux, kind: virtualMachineKnd, object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, noFirmware))},
		{name: "a VM with a template from a DataSource", writer: flux, kind: virtualMachineKnd, object: virtualMachine(`{metadata: {name: d}, spec: {sourceRef: {kind: DataSource, name: golden}}}`, vmiSpec(dvVolume, noFirmware))},
		{name: "a VM with a template without a spec", writer: flux, kind: virtualMachineKnd, object: virtualMachine(`{metadata: {name: d}}`, vmiSpec(dvVolume, noFirmware))},
		{name: "an update that adds a registry template next to a stored template from a DataSource", writer: flux, kind: virtualMachineKnd, old: virtualMachine(`{metadata: {name: s}, spec: {sourceRef: {kind: DataSource, name: golden}}}`, vmiSpec(dvVolume, noFirmware)), object: virtualMachine(`{metadata: {name: s}, spec: {sourceRef: {kind: DataSource, name: golden}}}, `+dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "an update that adds a registry template next to a stored template without a spec", writer: flux, kind: virtualMachineKnd, old: virtualMachine(`{metadata: {name: d}}`, vmiSpec(dvVolume, noFirmware)), object: virtualMachine(`{metadata: {name: d}}, `+dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "a hotplug into a VM with a stored registry template", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(dvTemplate(registrySource), vmiSpec(volumes(dvVolume, hotplugVolume), noFirmware))},
		{name: "an update that changes a stored registry template", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(dvTemplate(registrySource2), vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "an update that drops a stored registry template", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, noFirmware))},
		{name: "a hotplug into a VM with a stored registry template next to an HTTP template", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource)+", "+dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(dvTemplate(httpSource)+", "+dvTemplate(registrySource), vmiSpec(volumes(dvVolume, hotplugVolume), noFirmware))},
		{name: "a VM with a VDDK template", writer: flux, kind: virtualMachineKnd, object: virtualMachine(dvTemplate(vddkSource), vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "a VM with a VDDK template without an init image", writer: flux, kind: virtualMachineKnd, object: virtualMachine(dvTemplate(vddkNoInitImage), vmiSpec(dvVolume, noFirmware))},
		{name: "a hotplug into a VM with a stored VDDK template", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(vddkSource), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(dvTemplate(vddkSource), vmiSpec(volumes(dvVolume, hotplugVolume), noFirmware))},
		{name: "a hotplug into a VM with a stored registry template next to a VDDK template without an init image", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(vddkNoInitImage)+", "+dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(dvTemplate(vddkNoInitImage)+", "+dvTemplate(registrySource), vmiSpec(volumes(dvVolume, hotplugVolume), noFirmware))},
		{name: "a VM without dataVolumeTemplates and its update", writer: flux, kind: virtualMachineKnd, old: templatelessVM(vmiSpec(dvVolume, noFirmware)), object: templatelessVM(vmiSpec(volumes(dvVolume, hotplugVolume), noFirmware))},
		{name: "an update that gives a VM without dataVolumeTemplates a registry template", writer: flux, kind: virtualMachineKnd, old: templatelessVM(vmiSpec(dvVolume, noFirmware)), object: virtualMachine(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "a VM pool with a registry template", writer: flux, kind: vmPoolKind, object: virtualMachinePool("1", poolTemplate(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware))), refusal: "VirtualMachinePool p: a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "a VM pool scaled with a stored registry template", writer: flux, kind: vmPoolKind, old: virtualMachinePool("1", poolTemplate(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware))), object: virtualMachinePool("2", poolTemplate(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)))},
		{name: "a VM pool whose VM template has no spec", writer: flux, kind: vmPoolKind, object: virtualMachinePool("1", `{metadata: {name: t}}`)},
		{name: "an update that gives a VM pool whose VM template has no spec a registry template", writer: flux, kind: vmPoolKind, old: virtualMachinePool("1", `{metadata: {name: t}}`), object: virtualMachinePool("1", poolTemplate(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware))), refusal: "a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "a VM pool whose VMI template has no spec", writer: flux, kind: vmPoolKind, object: virtualMachinePool("1", `{spec: {template: {metadata: {name: t}}}}`)},
		{name: "an update that gives a VM pool whose VMI template had no spec a containerDisk", writer: flux, kind: vmPoolKind, old: virtualMachinePool("1", `{spec: {template: {metadata: {name: t}}}}`), object: virtualMachinePool("1", `{spec: {template: {spec: `+vmiSpec(containerDisk("registry.example.org/x"), noFirmware)+`}}}`), refusal: "a containerDisk volume is refused"},
		{name: "a VM pool without a VM template", writer: flux, kind: vmPoolKind, object: `{apiVersion: pool.kubevirt.io/v1beta1, kind: VirtualMachinePool, metadata: {name: p, namespace: tenant-test}, spec: {replicas: 1}}`},
		{name: "an update that gives a VM pool without a VM template a registry template", writer: flux, kind: vmPoolKind, old: `{apiVersion: pool.kubevirt.io/v1beta1, kind: VirtualMachinePool, metadata: {name: p, namespace: tenant-test}, spec: {replicas: 1}}`, object: virtualMachinePool("1", poolTemplate(dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware))), refusal: "a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "a VM pool whose VM template has no VMI template", writer: flux, kind: vmPoolKind, object: virtualMachinePool("1", `{spec: {dataVolumeTemplates: []}}`)},
		{name: "an update that gives a VM pool without a VMI template a containerDisk", writer: flux, kind: vmPoolKind, old: virtualMachinePool("1", `{spec: {dataVolumeTemplates: []}}`), object: virtualMachinePool("1", poolTemplate("", vmiSpec(containerDisk("registry.example.org/x"), noFirmware))), refusal: "a containerDisk volume is refused"},

		{name: "a claim without annotations", writer: flux, kind: pvcKind, object: claim("")},
		{name: "a claim with unrelated annotations", writer: flux, kind: pvcKind, object: claim(`{example.org/a: b}`)},
		{name: "a claim with an HTTP import", writer: flux, kind: pvcKind, object: claim(httpImportAnnotations)},
		{name: "a claim with an HTTP endpoint and no source", writer: flux, kind: pvcKind, object: claim(`{cdi.kubevirt.io/storage.import.endpoint: "https://example.org/disk.img"}`)},
		{name: "a claim with a VDDK import and no init image", writer: flux, kind: pvcKind, object: claim(`{cdi.kubevirt.io/storage.import.source: vddk, cdi.kubevirt.io/storage.import.endpoint: "https://vcenter.example.org"}`)},
		{name: "a claim with an S3 import", writer: flux, kind: pvcKind, object: claim(`{cdi.kubevirt.io/storage.import.source: s3, cdi.kubevirt.io/storage.import.endpoint: "s3://bucket/disk.img"}`)},
		{name: "an update that leaves a claim with an S3 source and a VDDK init image alone", writer: flux, kind: pvcKind, old: claim(`{cdi.kubevirt.io/storage.import.source: s3, cdi.kubevirt.io/storage.import.endpoint: "s3://bucket/disk.img", cdi.kubevirt.io/storage.pod.vddk.initimageurl: registry.example.org/vddk}`), object: strings.Replace(claim(`{cdi.kubevirt.io/storage.import.source: s3, cdi.kubevirt.io/storage.import.endpoint: "s3://bucket/disk.img", cdi.kubevirt.io/storage.pod.vddk.initimageurl: registry.example.org/vddk}`), "{name: c,", "{name: c, labels: {a: b},", 1)},
		{name: "a VM with S3 import annotations on a template", writer: flux, kind: virtualMachineKnd, object: virtualMachine(annotatedTemplate(`{cdi.kubevirt.io/storage.import.source: s3, cdi.kubevirt.io/storage.import.endpoint: "s3://bucket/disk.img"}`, `{blank: {}}`), vmiSpec(dvVolume, noFirmware))},
		{name: "a hotplug into a VM with a stored registry template next to a template with S3 import annotations", writer: flux, kind: virtualMachineKnd, old: virtualMachine(annotatedTemplate(`{cdi.kubevirt.io/storage.import.source: s3, cdi.kubevirt.io/storage.import.endpoint: "s3://bucket/disk.img"}`, `{blank: {}}`)+", "+dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(annotatedTemplate(`{cdi.kubevirt.io/storage.import.source: s3, cdi.kubevirt.io/storage.import.endpoint: "s3://bucket/disk.img"}`, `{blank: {}}`)+", "+dvTemplate(registrySource), vmiSpec(volumes(dvVolume, hotplugVolume), noFirmware))},
		{name: "a claim with a registry import", writer: flux, kind: pvcKind, object: claim(registryImportAnnotations), refusal: "PersistentVolumeClaim c: CDI import annotations that pull an image (cdi.kubevirt.io/storage.import.source=registry, cdi.kubevirt.io/storage.import.endpoint=docker://registry.example.org/x, cdi.kubevirt.io/storage.import.registryImportMethod=node) are refused"},
		{name: "a claim with a docker endpoint and no source", writer: tenantSA, kind: pvcKind, object: claim(`{cdi.kubevirt.io/storage.import.endpoint: "docker://registry.example.org/x"}`), refusal: "CDI import annotations that pull an image"},
		{name: "a claim with a registry import method only", writer: flux, kind: pvcKind, object: claim(`{cdi.kubevirt.io/storage.import.registryImportMethod: node}`), refusal: "CDI import annotations that pull an image"},
		{name: "a claim with a registry image stream", writer: flux, kind: pvcKind, object: claim(`{cdi.kubevirt.io/storage.import.registryImageStream: "true"}`), refusal: "CDI import annotations that pull an image"},
		{name: "a claim with a VDDK init image", writer: flux, kind: pvcKind, object: claim(vddkInitAnnotation), refusal: "CDI import annotations that pull an image"},
		{name: "CDI writes a claim with a registry import", writer: cdi, kind: pvcKind, object: claim(registryImportAnnotations)},
		{name: "an update that leaves a claim's stored registry import alone", writer: flux, kind: pvcKind, old: claim(registryImportAnnotations), object: strings.Replace(claim(registryImportAnnotations), "{name: c,", "{name: c, labels: {a: b},", 1)},
		{name: "an update that changes a claim's stored registry endpoint", writer: flux, kind: pvcKind, old: claim(registryImportAnnotations), object: claim(strings.Replace(registryImportAnnotations, "registry.example.org/x", "registry.example.org/y", 1)), refusal: "CDI import annotations that pull an image"},
		{name: "an update that moves a claim's stored node-pull endpoint off docker://", writer: flux, kind: pvcKind, old: claim(registryImportAnnotations), object: claim(`{cdi.kubevirt.io/storage.import.source: registry, cdi.kubevirt.io/storage.import.endpoint: "https://registry.example.org/y", cdi.kubevirt.io/storage.import.registryImportMethod: node}`), refusal: "CDI import annotations that pull an image"},
		{name: "an update that moves a claim's stored node-pull endpoint to a bare host", writer: flux, kind: pvcKind, old: claim(registryImportAnnotations), object: claim(`{cdi.kubevirt.io/storage.import.source: registry, cdi.kubevirt.io/storage.import.endpoint: "registry.example.org/y", cdi.kubevirt.io/storage.import.registryImportMethod: node}`), refusal: "CDI import annotations that pull an image"},
		{name: "a claim with a registry import from a bare host", writer: flux, kind: pvcKind, object: claim(`{cdi.kubevirt.io/storage.import.source: registry, cdi.kubevirt.io/storage.import.endpoint: registry.example.org/x}`), refusal: "CDI import annotations that pull an image (cdi.kubevirt.io/storage.import.source=registry, cdi.kubevirt.io/storage.import.endpoint=registry.example.org/x)"},
		{name: "an update that changes a claim's HTTP import endpoint", writer: flux, kind: pvcKind, old: claim(`{cdi.kubevirt.io/storage.import.source: http, cdi.kubevirt.io/storage.import.endpoint: "https://example.org/disk.img"}`), object: claim(`{cdi.kubevirt.io/storage.import.source: http, cdi.kubevirt.io/storage.import.endpoint: "https://example.org/other.img"}`)},
		{name: "an update that moves a template's stored node-pull endpoint off docker://", writer: flux, kind: virtualMachineKnd, old: virtualMachine(annotatedTemplate(registryImportAnnotations, `{blank: {}}`), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(annotatedTemplate(`{cdi.kubevirt.io/storage.import.source: registry, cdi.kubevirt.io/storage.import.endpoint: "https://registry.example.org/y", cdi.kubevirt.io/storage.import.registryImportMethod: node}`, `{blank: {}}`), vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source"},
		{name: "an update that drops a claim's stored registry import", writer: flux, kind: pvcKind, old: claim(registryImportAnnotations), object: claim("")},
		{name: "an update that gives a claim without annotations a registry import", writer: flux, kind: pvcKind, old: claim(""), object: claim(registryImportAnnotations), refusal: "CDI import annotations that pull an image"},
		{name: "a DataVolume with a VDDK init image annotation", writer: flux, kind: dataVolumeKind, object: annotatedDataVolume(vddkInitAnnotation, vddkNoInitImage), refusal: "DataVolume d: CDI import annotations that pull an image"},
		{name: "an upload DataVolume with registry import annotations", writer: flux, kind: dataVolumeKind, object: annotatedDataVolume(registryImportAnnotations, `{upload: {}}`), refusal: "CDI import annotations that pull an image"},
		{name: "a DataVolume with unrelated annotations", writer: flux, kind: dataVolumeKind, object: annotatedDataVolume(`{example.org/a: b}`, httpSource)},
		{name: "a DataImportCron with a VDDK init image in its template annotations", writer: flux, kind: dataImportCronKind, object: dataImportCron(`{metadata: {annotations: ` + vddkInitAnnotation + `}, spec: {source: {pvc: {namespace: n, name: p}}}}`), refusal: "DataImportCron c: CDI import annotations that pull an image"},
		{name: "a DataImportCron whose template metadata has no annotations", writer: flux, kind: dataImportCronKind, object: dataImportCron(`{metadata: {name: t}, spec: {source: {pvc: {namespace: n, name: p}}}}`)},
		{name: "an update that leaves a DataImportCron's template annotations alone", writer: flux, kind: dataImportCronKind, old: dataImportCron(`{metadata: {annotations: ` + vddkInitAnnotation + `}, spec: {source: {pvc: {namespace: n, name: p}}}}`), object: strings.Replace(dataImportCron(`{metadata: {annotations: `+vddkInitAnnotation+`}, spec: {source: {pvc: {namespace: n, name: p}}}}`), `"0 * * * *"`, `"30 * * * *"`, 1)},
		{name: "an update that gives a DataImportCron without template metadata a VDDK init image annotation", writer: flux, kind: dataImportCronKind, old: dataImportCron(`{spec: {source: {pvc: {namespace: n, name: p}}}}`), object: dataImportCron(`{metadata: {annotations: ` + vddkInitAnnotation + `}, spec: {source: {pvc: {namespace: n, name: p}}}}`), refusal: "CDI import annotations that pull an image"},
		{name: "a VM with a VDDK init image annotation on an upload template", writer: flux, kind: virtualMachineKnd, object: virtualMachine(annotatedTemplate(vddkInitAnnotation, `{upload: {}}`), vmiSpec(dvVolume, noFirmware)), refusal: "VirtualMachine v: a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "a VM with registry import annotations on a blank template", writer: flux, kind: virtualMachineKnd, object: virtualMachine(annotatedTemplate(registryImportAnnotations, `{blank: {}}`), vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "a VM with a registry import from a bare host on a template", writer: flux, kind: virtualMachineKnd, object: virtualMachine(annotatedTemplate(`{cdi.kubevirt.io/storage.import.source: registry, cdi.kubevirt.io/storage.import.endpoint: registry.example.org/x}`, `{blank: {}}`), vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source"},
		{name: "a VM with only a docker endpoint on a template", writer: flux, kind: virtualMachineKnd, object: virtualMachine(annotatedTemplate(`{cdi.kubevirt.io/storage.import.endpoint: "docker://registry.example.org/x"}`, `{blank: {}}`), vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source"},
		{name: "a VM with HTTP import annotations on a template", writer: flux, kind: virtualMachineKnd, object: virtualMachine(annotatedTemplate(httpImportAnnotations, `{blank: {}}`), vmiSpec(dvVolume, noFirmware))},
		{name: "a VM with unrelated template annotations", writer: flux, kind: virtualMachineKnd, object: virtualMachine(annotatedTemplate(`{example.org/a: b}`, httpSource), vmiSpec(dvVolume, noFirmware))},
		{name: "a VM with a template without metadata", writer: flux, kind: virtualMachineKnd, object: virtualMachine(`{spec: {source: {blank: {}}}}`, vmiSpec(dvVolume, noFirmware))},
		{name: "a hotplug into a VM with a stored annotated template", writer: flux, kind: virtualMachineKnd, old: virtualMachine(annotatedTemplate(vddkInitAnnotation, `{upload: {}}`), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(annotatedTemplate(vddkInitAnnotation, `{upload: {}}`), vmiSpec(volumes(dvVolume, hotplugVolume), noFirmware))},
		{name: "a VM pool with a VDDK init image annotation on a template", writer: flux, kind: vmPoolKind, object: virtualMachinePool("1", poolTemplate(annotatedTemplate(vddkInitAnnotation, `{upload: {}}`), vmiSpec(dvVolume, noFirmware))), refusal: "VirtualMachinePool p: a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},

		{name: "an update that leaves a DataVolume's stored import annotation alone", writer: flux, kind: dataVolumeKind, old: annotatedDataVolume(vddkInitAnnotation, vddkNoInitImage), object: strings.Replace(annotatedDataVolume(vddkInitAnnotation, vddkNoInitImage), "{name: d,", "{name: d, labels: {a: b},", 1)},
		{name: "an update that leaves a claim with an HTTP source and a VDDK init image alone", writer: flux, kind: pvcKind, old: claim(`{cdi.kubevirt.io/storage.import.source: http, cdi.kubevirt.io/storage.import.endpoint: "https://example.org/disk.img", cdi.kubevirt.io/storage.pod.vddk.initimageurl: registry.example.org/vddk}`), object: strings.Replace(claim(`{cdi.kubevirt.io/storage.import.source: http, cdi.kubevirt.io/storage.import.endpoint: "https://example.org/disk.img", cdi.kubevirt.io/storage.pod.vddk.initimageurl: registry.example.org/vddk}`), "{name: c,", "{name: c, labels: {a: b},", 1)},
		{name: "a hotplug into a VM with a stored registry template next to a template with HTTP import annotations", writer: flux, kind: virtualMachineKnd, old: virtualMachine(annotatedTemplate(httpImportAnnotations, `{blank: {}}`)+", "+dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(annotatedTemplate(httpImportAnnotations, `{blank: {}}`)+", "+dvTemplate(registrySource), vmiSpec(volumes(dvVolume, hotplugVolume), noFirmware))},
		{name: "an update that adds a registry template next to a stored template without metadata", writer: flux, kind: virtualMachineKnd, old: virtualMachine(`{spec: {source: {blank: {}}}}`, vmiSpec(dvVolume, noFirmware)), object: virtualMachine(`{spec: {source: {blank: {}}}}, `+dvTemplate(registrySource), vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source, a VDDK init image or CDI import annotations that pull an image is refused"},
		{name: "an update that gives a DataImportCron without a template an annotated template", writer: flux, kind: dataImportCronKind, old: `{apiVersion: cdi.kubevirt.io/v1beta1, kind: DataImportCron, metadata: {name: c, namespace: tenant-test}, spec: {schedule: "0 * * * *", managedDataSource: c}}`, object: dataImportCron(`{metadata: {annotations: ` + vddkInitAnnotation + `}, spec: {source: {pvc: {namespace: n, name: p}}}}`), refusal: "CDI import annotations that pull an image"},
		{name: "an update that gives a DataImportCron template without annotations a VDDK init image annotation", writer: flux, kind: dataImportCronKind, old: dataImportCron(`{metadata: {name: t}, spec: {source: {pvc: {namespace: n, name: p}}}}`), object: dataImportCron(`{metadata: {annotations: ` + vddkInitAnnotation + `}, spec: {source: {pvc: {namespace: n, name: p}}}}`), refusal: "CDI import annotations that pull an image"},

		{name: "a VMI with a containerDisk", writer: tenantSA, kind: vmiKind, object: virtualMachineInstance(vmiSpec(containerDisk("registry.example.org/x"), noFirmware)), refusal: "VirtualMachineInstance i: a containerDisk volume is refused"},
		{name: "a VMI replica set with a containerDisk", writer: flux, kind: replicaSetKind, object: replicaSet(`{spec: ` + vmiSpec(containerDisk("registry.example.org/x"), noFirmware) + `}`), refusal: "VirtualMachineInstanceReplicaSet r: a containerDisk volume is refused"},
		{name: "a VM pool with a containerDisk", writer: flux, kind: vmPoolKind, object: virtualMachinePool("1", poolTemplate(dvTemplate(httpSource), vmiSpec(containerDisk("registry.example.org/x"), noFirmware))), refusal: "VirtualMachinePool p: a containerDisk volume is refused"},
		{name: "a hotplug into a VM with a stored containerDisk", writer: flux, kind: virtualMachineKnd, old: cdVM, object: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(dvVolume, containerDisk("registry.example.org/x"), hotplugVolume), noFirmware))},
		{name: "an update that changes a stored containerDisk image", writer: flux, kind: virtualMachineKnd, old: cdVM, object: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(dvVolume, containerDisk("registry.example.org/y")), noFirmware)), refusal: "a containerDisk volume is refused"},
		{name: "an update that drops one of two stored containerDisks", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(`{name: c1, containerDisk: {image: registry.example.org/x}}`, `{name: c2, containerDisk: {image: registry.example.org/y}}`), noFirmware)), object: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(`{name: c1, containerDisk: {image: registry.example.org/x}}`), noFirmware))},
		{name: "an update that reorders stored containerDisks", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(`{name: c1, containerDisk: {image: registry.example.org/x}}`, `{name: c2, containerDisk: {image: registry.example.org/y}}`), noFirmware)), object: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(`{name: c2, containerDisk: {image: registry.example.org/y}}`, `{name: c1, containerDisk: {image: registry.example.org/x}}`), noFirmware))},
		{name: "an update that adds a containerDisk next to a stored one", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(`{name: c1, containerDisk: {image: registry.example.org/x}}`), noFirmware)), object: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(`{name: c1, containerDisk: {image: registry.example.org/x}}`, `{name: c2, containerDisk: {image: registry.example.org/y}}`), noFirmware)), refusal: "a containerDisk volume is refused"},
		{name: "an update that changes a field of a stored containerDisk", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(`{name: c1, containerDisk: {image: registry.example.org/x}}`), noFirmware)), object: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(`{name: c1, containerDisk: {image: registry.example.org/x, imagePullPolicy: Always}}`), noFirmware)), refusal: "a containerDisk volume is refused"},
		{name: "an update that drops one of two stored registry templates", writer: flux, kind: virtualMachineKnd, old: virtualMachine("{metadata: {name: a}, spec: {source: {registry: {url: \"docker://registry.example.org/x\"}}}}, {metadata: {name: b}, spec: {source: {registry: {url: \"docker://registry.example.org/y\"}}}}", vmiSpec(dvVolume, noFirmware)), object: virtualMachine("{metadata: {name: a}, spec: {source: {registry: {url: \"docker://registry.example.org/x\"}}}}", vmiSpec(dvVolume, noFirmware))},
		{name: "an update that reorders stored registry templates", writer: flux, kind: virtualMachineKnd, old: virtualMachine("{metadata: {name: a}, spec: {source: {registry: {url: \"docker://registry.example.org/x\"}}}}, {metadata: {name: b}, spec: {source: {registry: {url: \"docker://registry.example.org/y\"}}}}", vmiSpec(dvVolume, noFirmware)), object: virtualMachine("{metadata: {name: b}, spec: {source: {registry: {url: \"docker://registry.example.org/y\"}}}}, {metadata: {name: a}, spec: {source: {registry: {url: \"docker://registry.example.org/x\"}}}}", vmiSpec(dvVolume, noFirmware))},
		{name: "an update that adds a registry template next to a stored one", writer: flux, kind: virtualMachineKnd, old: virtualMachine("{metadata: {name: a}, spec: {source: {registry: {url: \"docker://registry.example.org/x\"}}}}", vmiSpec(dvVolume, noFirmware)), object: virtualMachine("{metadata: {name: a}, spec: {source: {registry: {url: \"docker://registry.example.org/x\"}}}}, {metadata: {name: b}, spec: {source: {registry: {url: \"docker://registry.example.org/y\"}}}}", vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source"},
		{name: "an update that changes a field of a stored registry template", writer: flux, kind: virtualMachineKnd, old: virtualMachine("{metadata: {name: a}, spec: {source: {registry: {url: \"docker://registry.example.org/x\"}}}}", vmiSpec(dvVolume, noFirmware)), object: virtualMachine("{metadata: {name: a}, spec: {source: {registry: {url: \"docker://registry.example.org/x\"}}, storage: {resources: {requests: {storage: 2Gi}}}}}", vmiSpec(dvVolume, noFirmware)), refusal: "a dataVolumeTemplate with a registry source"},
		{name: "an update that drops one of a claim's stored import annotations", writer: flux, kind: pvcKind, old: claim(registryImportAnnotations), object: claim(`{cdi.kubevirt.io/storage.import.source: registry, cdi.kubevirt.io/storage.import.endpoint: "docker://registry.example.org/x"}`)},
		{name: "an update that adds an import annotation next to stored ones", writer: flux, kind: pvcKind, old: claim(registryImportAnnotations), object: claim(`{cdi.kubevirt.io/storage.import.source: registry, cdi.kubevirt.io/storage.import.endpoint: "docker://registry.example.org/x", cdi.kubevirt.io/storage.import.registryImportMethod: node, cdi.kubevirt.io/storage.import.registryImageStream: "true"}`), refusal: "CDI import annotations that pull an image"},
		{name: "an update that drops a stored containerDisk", writer: flux, kind: virtualMachineKnd, old: cdVM, object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, noFirmware))},
		{name: "an update of a VMI that keeps its containerDisk", writer: tenantSA, kind: vmiKind, old: virtualMachineInstance(vmiSpec(containerDisk("registry.example.org/x"), noFirmware)), object: virtualMachineInstance(vmiSpec(volumes(containerDisk("registry.example.org/x"), hotplugVolume), noFirmware))},
		{name: "an update of a VMI replica set that keeps its containerDisk", writer: flux, kind: replicaSetKind, old: replicaSet(`{spec: ` + vmiSpec(containerDisk("registry.example.org/x"), noFirmware) + `}`), object: strings.Replace(replicaSet(`{spec: `+vmiSpec(containerDisk("registry.example.org/x"), noFirmware)+`}`), "replicas: 1", "replicas: 2", 1)},
		{name: "a VMI replica set whose template has no spec", writer: flux, kind: replicaSetKind, object: replicaSet(`{metadata: {name: t}}`)},
		{name: "a VMI replica set without a template", writer: flux, kind: replicaSetKind, object: `{apiVersion: kubevirt.io/v1, kind: VirtualMachineInstanceReplicaSet, metadata: {name: r, namespace: tenant-test}, spec: {replicas: 1}}`},
		{name: "an update that gives a VMI replica set without a template a containerDisk", writer: flux, kind: replicaSetKind, old: `{apiVersion: kubevirt.io/v1, kind: VirtualMachineInstanceReplicaSet, metadata: {name: r, namespace: tenant-test}, spec: {replicas: 1}}`, object: replicaSet(`{spec: ` + vmiSpec(containerDisk("registry.example.org/x"), noFirmware) + `}`), refusal: "a containerDisk volume is refused"},
		{name: "an update that gives a VMI replica set without a template spec a containerDisk", writer: flux, kind: replicaSetKind, old: replicaSet(`{metadata: {name: t}}`), object: replicaSet(`{spec: ` + vmiSpec(containerDisk("registry.example.org/x"), noFirmware) + `}`), refusal: "a containerDisk volume is refused"},
		{name: "a VM without volumes and its update", writer: flux, kind: virtualMachineKnd, old: virtualMachine("", `{domain: {devices: {}}}`), object: virtualMachine("", `{domain: {devices: {}}, terminationGracePeriodSeconds: 0}`)},
		{name: "an update that gives a VM without volumes a containerDisk", writer: flux, kind: virtualMachineKnd, old: virtualMachine("", `{domain: {devices: {}}}`), object: virtualMachine("", vmiSpec(containerDisk("registry.example.org/x"), noFirmware)), refusal: "a containerDisk volume is refused"},

		{name: "a VM with a kernelBoot container", writer: flux, kind: virtualMachineKnd, object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelBoot("registry.example.org/k"))), refusal: "VirtualMachine v: a kernelBoot container is refused"},
		{name: "a VMI with a kernelBoot container", writer: tenantAdmin, kind: vmiKind, object: virtualMachineInstance(vmiSpec(dvVolume, kernelBoot("registry.example.org/k"))), refusal: "VirtualMachineInstance i: a kernelBoot container is refused"},
		{name: "a VM with kernel arguments and no kernelBoot container", writer: flux, kind: virtualMachineKnd, object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelArgsOnly))},
		{name: "a VM with firmware and no kernelBoot", writer: flux, kind: virtualMachineKnd, object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, efiFirmware))},
		{name: "a hotplug into a VM with a stored kernelBoot container", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelBoot("registry.example.org/k"))), object: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(dvVolume, hotplugVolume), kernelBoot("registry.example.org/k")))},
		{name: "an update that changes a stored kernelBoot image", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelBoot("registry.example.org/k"))), object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelBoot("registry.example.org/l"))), refusal: "a kernelBoot container is refused"},
		{name: "an update that drops a stored kernelBoot container", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelBoot("registry.example.org/k"))), object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, noFirmware))},
		{name: "a hotplug into a VM whose stored kernelBoot has only kernel arguments", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelArgsOnly)), object: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(dvVolume, hotplugVolume), kernelArgsOnly))},
		{name: "a hotplug into a VM with stored firmware and no kernelBoot", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, efiFirmware)), object: virtualMachine(dvTemplate(httpSource), vmiSpec(volumes(dvVolume, hotplugVolume), efiFirmware))},
		{name: "a VM whose VMI template has no domain", writer: flux, kind: virtualMachineKnd, object: virtualMachine(dvTemplate(httpSource), `{volumes: [`+dvVolume+`]}`)},
		{name: "an update that gives a VM without a domain a kernelBoot container", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), `{volumes: [`+dvVolume+`]}`), object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelBoot("registry.example.org/k"))), refusal: "a kernelBoot container is refused"},
		{name: "an update that gives a VM without firmware a kernelBoot container", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, noFirmware)), object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelBoot("registry.example.org/k"))), refusal: "a kernelBoot container is refused"},
		{name: "an update that gives a VM with firmware and no kernelBoot a kernelBoot container", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, efiFirmware)), object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelBoot("registry.example.org/k"))), refusal: "a kernelBoot container is refused"},
		{name: "an update that gives a VM with kernel arguments a kernelBoot container", writer: flux, kind: virtualMachineKnd, old: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelArgsOnly)), object: virtualMachine(dvTemplate(httpSource), vmiSpec(dvVolume, kernelBoot("registry.example.org/k"))), refusal: "a kernelBoot container is refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := imageObject(t, tc.object)
			var newObj, oldObj runtime.Object = obj, nil
			op := admission.Create
			if tc.old != "" {
				oldObj = imageObject(t, tc.old)
				op = admission.Update
			}
			plural := strings.ToLower(tc.kind.Kind) + "s"
			gvr := tc.kind.GroupVersion().WithResource(plural)
			attrs := admission.NewAttributesRecord(newObj, oldObj, tc.kind, "tenant-test", obj.GetName(), gvr, "", op, nil, false, &user.DefaultInfo{Name: tc.writer.name, Groups: append([]string{"system:authenticated"}, tc.writer.groups...)})
			versioned := &admission.VersionedAttributes{Attributes: attrs, VersionedObject: admission.NewLazyObject(newObj), VersionedOldObject: admission.NewLazyObject(oldObj), VersionedKind: tc.kind}

			result := validator.Validate(context.Background(), gvr, versioned, nil, nil, celconfig.RuntimeCELCostBudget, nil)
			var denials []string
			for _, d := range result.Decisions {
				if d.Evaluation == validating.EvalError {
					t.Fatalf("evaluation error: %s", d.Message)
				}
				if d.Action == validating.ActionDeny {
					denials = append(denials, d.Message)
				}
			}
			if tc.refusal == "" {
				if len(denials) != 0 {
					t.Fatalf("denied: %v", denials)
				}
				return
			}
			if len(denials) != 1 || !strings.Contains(denials[0], tc.refusal) {
				t.Fatalf("denials = %v, want one containing %q", denials, tc.refusal)
			}
		})
	}
}
