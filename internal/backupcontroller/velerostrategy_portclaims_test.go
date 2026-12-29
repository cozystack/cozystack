// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

var vmInstanceGVR = schema.GroupVersionResource{Group: "apps.cozystack.io", Version: "v1alpha1", Resource: "vminstances"}

func portClaimListKinds() map[schema.GroupVersionResource]string {
	return map[schema.GroupVersionResource]string{
		portClaimGVR:  "PortClaimList",
		vmInstanceGVR: "VMInstanceList",
	}
}

// testPortClaim builds a PortClaim as the vm-instance chart renders it, with
// the identity cozyplane pinned in status (empty ip/mac leave status out).
func testPortClaim(ns, name, release, network, ip, mac string) *unstructured.Unstructured {
	pc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "sdn.cozystack.io/v1alpha1",
		"kind":       "PortClaim",
		"metadata": map[string]any{
			"name":      name,
			"namespace": ns,
			"labels":    map[string]any{appInstanceLabel: release},
		},
		"spec": map[string]any{
			"vpcRef": map[string]any{"namespace": ns, "name": vpcNamePrefix + network},
		},
	}}
	if ip != "" || mac != "" {
		_ = unstructured.SetNestedField(pc.Object, map[string]any{"ip": ip, "mac": mac}, "status")
	}
	return pc
}

func testVMInstance(ns, name string, networks ...string) *unstructured.Unstructured {
	nets := []any{}
	for _, n := range networks {
		nets = append(nets, map[string]any{"name": n})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps.cozystack.io/v1alpha1",
		"kind":       "VMInstance",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{
			"disks":    []any{map[string]any{"name": "system"}},
			"networks": nets,
		},
	}}
}

// The primary claim is named after the VM, a secondary one may carry a hashed
// name; both are found by release label and matched to their network by VPC,
// in the order of spec.networks. Another VM's claim and a claim that pinned
// nothing yet are left out.
func TestCollectPortClaims_MatchesClaimsToNetworks(t *testing.T) {
	ns := "tenant-root"
	release := vmNamePrefix + "test"
	objs := []runtime.Object{
		testPortClaim(ns, "vm-instance-test.0a1b2c3d4e", release, "back", "10.1.0.7", "02:00:00:00:00:02"),
		testPortClaim(ns, release, release, "front", "10.0.0.5", "02:00:00:00:00:01"),
		testPortClaim(ns, release+".idle", release, "idle", "", ""),
		testPortClaim(ns, "vm-instance-other", "vm-instance-other", "front", "10.0.0.9", "02:00:00:00:00:09"),
	}
	r := &BackupJobReconciler{Interface: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), portClaimListKinds(), objs...)}

	// The values pin the address of "back" and leave "front" to the network.
	app := testVMInstance(ns, "test", "front", "back", "idle")
	nets, _, _ := unstructured.NestedSlice(app.Object, "spec", "networks")
	nets[1].(map[string]any)["ip"] = "10.1.0.7"
	_ = unstructured.SetNestedSlice(app.Object, nets, "spec", "networks")

	got, err := r.collectPortClaims(context.Background(), app, ns)
	if err != nil {
		t.Fatalf("collectPortClaims: %v", err)
	}
	want := []portClaimResource{
		{Name: release, Network: "front", IP: "10.0.0.5", MAC: "02:00:00:00:00:01"},
		{Name: "vm-instance-test.0a1b2c3d4e", Network: "back", IP: "10.1.0.7", MAC: "02:00:00:00:00:02", Pinned: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("collectPortClaims = %+v, want %+v", got, want)
	}
}

// On the OVN variant the PortClaim API is not served: the backup goes on
// without claims instead of failing.
func TestCollectPortClaims_APIAbsent(t *testing.T) {
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), portClaimListKinds())
	dc.PrependReactor("list", "portclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(portClaimGVR.GroupResource(), "")
	})
	r := &BackupJobReconciler{Interface: dc}
	got, err := r.collectPortClaims(context.Background(), testVMInstance("tenant-root", "test", "front"), "tenant-root")
	if err != nil || got != nil {
		t.Errorf("collectPortClaims = %+v, %v; want nothing and no error", got, err)
	}
}

// The claims are recorded on the Velero Backup next to the disks and the OVN
// data, where createBackupResource copies them into Backup.status.
func TestCreateVeleroBackup_RecordsPortClaims(t *testing.T) {
	s := vmDiskTestScheme()
	ns := "tenant-root"
	release := vmNamePrefix + "test"
	app := testVMInstance(ns, "test", "front")
	bj := &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Name: "bj", Namespace: ns},
		Spec: backupsv1alpha1.BackupJobSpec{ApplicationRef: corev1.TypedLocalObjectReference{
			APIGroup: new("apps.cozystack.io"), Kind: vmInstanceKind, Name: "test",
		}},
	}
	strategy := &strategyv1alpha1.Velero{ObjectMeta: metav1.ObjectMeta{Name: "s"}}
	c := clientfake.NewClientBuilder().WithScheme(s).WithObjects(bj, strategy).Build()
	mapping := &meta.RESTMapping{
		Resource:         vmInstanceGVR,
		GroupVersionKind: schema.GroupVersionKind{Group: "apps.cozystack.io", Version: "v1alpha1", Kind: vmInstanceKind},
		Scope:            meta.RESTScopeNamespace,
	}
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), portClaimListKinds(),
		app, testPortClaim(ns, release, release, "front", "10.0.0.5", "02:00:00:00:00:01"))
	r := &BackupJobReconciler{Client: c, Interface: dc, RESTMapper: &mockRESTMapper{mapping: mapping}, Scheme: s, Recorder: record.NewFakeRecorder(10)}

	if err := r.createVeleroBackup(context.Background(), bj, strategy, &ResolvedBackupConfig{}); err != nil {
		t.Fatalf("createVeleroBackup: %v", err)
	}
	backups := &velerov1.BackupList{}
	if err := c.List(context.Background(), backups, client.InNamespace(veleroNamespace)); err != nil || len(backups.Items) != 1 {
		t.Fatalf("list Velero Backups: %v (%d items)", err, len(backups.Items))
	}
	ur := &runtime.RawExtension{Raw: []byte(backups.Items[0].Annotations[underlyingResourcesAnnotation])}
	res := getVMInstanceResources(ur)
	if res == nil {
		t.Fatal("no underlying resources recorded")
	}
	if len(res.DataVolumes) != 1 || res.DataVolumes[0].DataVolumeName != "vm-disk-system" {
		t.Errorf("DataVolumes = %+v, want the system disk kept next to the claims", res.DataVolumes)
	}
	want := []portClaimResource{{Name: release, Network: "front", IP: "10.0.0.5", MAC: "02:00:00:00:00:01"}}
	if !reflect.DeepEqual(res.PortClaims, want) {
		t.Errorf("PortClaims = %+v, want %+v", res.PortClaims, want)
	}
}

func makePortClaimUR(claims ...portClaimResource) *runtime.RawExtension {
	raw, _ := marshalUnderlyingResources(vmInstanceResources{PortClaims: claims})
	return raw
}

func modifierRules(t *testing.T, cm *corev1.ConfigMap) []resourceModifierRule {
	t.Helper()
	if cm == nil {
		return nil
	}
	var mods resourceModifiers
	if err := yaml.Unmarshal([]byte(cm.Data["resource-modifier-rules.yaml"]), &mods); err != nil {
		t.Fatalf("parse rules: %v", err)
	}
	return mods.ResourceModifierRules
}

func portClaimRules(rules []resourceModifierRule) []resourceModifierRule {
	var out []resourceModifierRule
	for _, rule := range rules {
		if rule.Conditions.GroupResource == portClaimGroupResource {
			out = append(out, rule)
		}
	}
	return out
}

func newPortClaimRestoreReconciler(t *testing.T, claims ...runtime.Object) *RestoreJobReconciler {
	t.Helper()
	r := newTestRestoreJobReconciler(t)
	r.Interface = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), portClaimListKinds(), claims...)
	return r
}

var (
	primaryClaim   = portClaimResource{Name: "vm-instance-test", Network: "front", IP: "10.0.0.5", MAC: "02:00:00:00:00:01"}
	secondaryClaim = portClaimResource{Name: "vm-instance-test.back", Network: "back", IP: "10.1.0.7", MAC: "02:00:00:00:00:02"}
)

// An in-place restore recreates each claim with the recorded identity in its
// spec, one rule per claim matched by its exact name.
func TestCreateResourceModifiersConfigMap_InPlace_PinsPortClaims(t *testing.T) {
	ns := "tenant-root"
	restoreJob := makeTestRestoreJob(ns, "rj")
	backup := makeTestBackup(ns, "test", vmInstanceKind)
	r := newPortClaimRestoreReconciler(t)

	cm, err := r.createResourceModifiersConfigMap(context.Background(), restoreJob, backup,
		makePortClaimUR(primaryClaim, secondaryClaim), restoreTarget{Namespace: ns, AppName: "test", AppKind: vmInstanceKind}, RestoreOptions{})
	if err != nil {
		t.Fatalf("createResourceModifiersConfigMap: %v", err)
	}
	rules := portClaimRules(modifierRules(t, cm))
	if len(rules) != 2 {
		t.Fatalf("got %d PortClaim rules, want 2: %+v", len(rules), rules)
	}
	for i, want := range []portClaimResource{primaryClaim, secondaryClaim} {
		rule := rules[i]
		if rule.Conditions.ResourceNameRegex != "^"+strings.ReplaceAll(want.Name, ".", `\.`)+"$" {
			t.Errorf("rule %d name regex = %q, want the exact name %q", i, rule.Conditions.ResourceNameRegex, want.Name)
		}
		if !reflect.DeepEqual(rule.Conditions.Namespaces, []string{ns}) {
			t.Errorf("rule %d namespaces = %v", i, rule.Conditions.Namespaces)
		}
		patch := portClaimPatch(t, rule)
		if patch.Spec.IP != want.IP || patch.Spec.MAC != want.MAC {
			t.Errorf("rule %d patch = %+v, want spec ip %s mac %s", i, patch, want.IP, want.MAC)
		}
		// The chart adopts the spec of a claim marked restored instead of
		// refusing it as an address its values do not ask for.
		if got := patch.Metadata.Annotations[addressOriginAnnotation]; got != addressOriginRestored {
			t.Errorf("rule %d %s = %q, want %q", i, addressOriginAnnotation, got, addressOriginRestored)
		}
	}
}

type portClaimPatchData struct {
	Metadata struct {
		Annotations map[string]any `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		IP  string `json:"ip"`
		MAC string `json:"mac"`
	} `json:"spec"`
}

func portClaimPatch(t *testing.T, rule resourceModifierRule) portClaimPatchData {
	t.Helper()
	var patch portClaimPatchData
	if err := yaml.Unmarshal([]byte(rule.MergePatches[0].PatchData), &patch); err != nil {
		t.Fatalf("patch %q: %v", rule.MergePatches[0].PatchData, err)
	}
	return patch
}

// A copy must not take the source VM's address, even with
// keepOriginalIpAndMac left at its default; nor does keepOriginalIpAndMac=false
// pin anything in place.
func TestCreateResourceModifiersConfigMap_PortClaimsNotPinned(t *testing.T) {
	ns := "tenant-root"
	cases := []struct {
		name   string
		target restoreTarget
		opts   RestoreOptions
	}{
		{"copy", restoreTarget{Namespace: "tenant-copy", AppName: "test", AppKind: vmInstanceKind, IsCopy: true}, RestoreOptions{}},
		{"keepOriginalIpAndMac=false", restoreTarget{Namespace: ns, AppName: "test", AppKind: vmInstanceKind}, RestoreOptions{KeepOriginalIpAndMac: new(false)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newPortClaimRestoreReconciler(t)
			cm, err := r.createResourceModifiersConfigMap(context.Background(), makeTestRestoreJob(ns, "rj"),
				makeTestBackup(ns, "test", vmInstanceKind), makePortClaimUR(primaryClaim), tc.target, tc.opts)
			if err != nil {
				t.Fatalf("createResourceModifiersConfigMap: %v", err)
			}
			if rules := portClaimRules(modifierRules(t, cm)); len(rules) != 0 {
				t.Errorf("got PortClaim rules %+v, want none", rules)
			}
		})
	}
}

// A claim that is still there holds the recorded identity (preparation
// deleted any other). Its spec is immutable, so Velero's update must see it
// unchanged: no rule for a claim the chart created, the claim's own ip/mac for
// one an earlier restore created.
func TestCreateResourceModifiersConfigMap_ExistingPortClaimKeepsSpec(t *testing.T) {
	ns := "tenant-root"
	chartMade := testPortClaim(ns, primaryClaim.Name, "vm-instance-test", "front", primaryClaim.IP, primaryClaim.MAC)
	restoreMade := testPortClaim(ns, secondaryClaim.Name, "vm-instance-test", "back", secondaryClaim.IP, secondaryClaim.MAC)
	_ = unstructured.SetNestedField(restoreMade.Object, secondaryClaim.IP, "spec", "ip")
	_ = unstructured.SetNestedField(restoreMade.Object, secondaryClaim.MAC, "spec", "mac")
	r := newPortClaimRestoreReconciler(t, chartMade, restoreMade)

	cm, err := r.createResourceModifiersConfigMap(context.Background(), makeTestRestoreJob(ns, "rj"),
		makeTestBackup(ns, "test", vmInstanceKind), makePortClaimUR(primaryClaim, secondaryClaim),
		restoreTarget{Namespace: ns, AppName: "test", AppKind: vmInstanceKind}, RestoreOptions{})
	if err != nil {
		t.Fatalf("createResourceModifiersConfigMap: %v", err)
	}
	rules := portClaimRules(modifierRules(t, cm))
	if len(rules) != 1 || !strings.Contains(rules[0].Conditions.ResourceNameRegex, "back") {
		t.Fatalf("PortClaim rules = %+v, want one for the claim whose spec already pins its identity", rules)
	}
	// A claim an earlier restore created is updated with the backed-up
	// metadata, which predates that restore; the rule must put the mark back,
	// or the claim keeps spec.ip without it and the chart refuses the VM.
	if got := portClaimPatch(t, rules[0]).Metadata.Annotations[addressOriginAnnotation]; got != addressOriginRestored {
		t.Errorf("patch for the claim an earlier restore created sets %s = %q, want %q", addressOriginAnnotation, got, addressOriginRestored)
	}
}

// Preparation deletes a claim that holds another identity, waits for it to be
// gone, and keeps one that holds the recorded identity.
func TestReleaseStalePortClaims(t *testing.T) {
	ns := "tenant-root"
	same := testPortClaim(ns, primaryClaim.Name, "vm-instance-test", "front", primaryClaim.IP, primaryClaim.MAC)
	other := testPortClaim(ns, secondaryClaim.Name, "vm-instance-test", "back", "10.1.0.99", "02:00:00:00:00:99")
	r := newPortClaimRestoreReconciler(t, same, other)
	restoreJob := makeTestRestoreJob(ns, "rj")
	ctx := context.Background()

	ready, err := r.releaseStalePortClaims(ctx, restoreJob, ns, []portClaimResource{primaryClaim, secondaryClaim})
	if err != nil || ready {
		t.Fatalf("first pass = %v, %v; want a wait for the deleted claim", ready, err)
	}
	pcs := r.Resource(portClaimGVR).Namespace(ns)
	if _, err := pcs.Get(ctx, primaryClaim.Name, metav1.GetOptions{}); err != nil {
		t.Errorf("claim holding the recorded identity was touched: %v", err)
	}
	if _, err := pcs.Get(ctx, secondaryClaim.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("claim holding another identity: %v, want it deleted", err)
	}

	ready, err = r.releaseStalePortClaims(ctx, restoreJob, ns, []portClaimResource{primaryClaim, secondaryClaim})
	if err != nil || !ready {
		t.Errorf("second pass = %v, %v; want ready", ready, err)
	}
}

// A second in-place restore over a VM an earlier restore brought back: its
// claims hold the recorded identity in spec and carry the mark, while the
// backup was taken before that restore and has no mark. Velero's update
// writes the backed-up metadata, so the rule has to carry the mark itself.
func TestCreateResourceModifiersConfigMap_RestoreOverRestoredClaimsKeepsTheMark(t *testing.T) {
	ns := "tenant-root"
	var live []runtime.Object
	for _, c := range []struct {
		want    portClaimResource
		network string
	}{{primaryClaim, "front"}, {secondaryClaim, "back"}} {
		pc := testPortClaim(ns, c.want.Name, "vm-instance-test", c.network, c.want.IP, c.want.MAC)
		_ = unstructured.SetNestedField(pc.Object, c.want.IP, "spec", "ip")
		_ = unstructured.SetNestedField(pc.Object, c.want.MAC, "spec", "mac")
		pc.SetAnnotations(map[string]string{addressOriginAnnotation: addressOriginRestored})
		live = append(live, pc)
	}
	r := newPortClaimRestoreReconciler(t, live...)

	cm, err := r.createResourceModifiersConfigMap(context.Background(), makeTestRestoreJob(ns, "rj"),
		makeTestBackup(ns, "test", vmInstanceKind), makePortClaimUR(primaryClaim, secondaryClaim),
		restoreTarget{Namespace: ns, AppName: "test", AppKind: vmInstanceKind}, RestoreOptions{})
	if err != nil {
		t.Fatalf("createResourceModifiersConfigMap: %v", err)
	}
	rules := portClaimRules(modifierRules(t, cm))
	if len(rules) != 2 {
		t.Fatalf("got %d PortClaim rules, want 2: %+v", len(rules), rules)
	}
	for i, want := range []portClaimResource{primaryClaim, secondaryClaim} {
		patch := portClaimPatch(t, rules[i])
		if patch.Spec.IP != want.IP || patch.Spec.MAC != want.MAC {
			t.Errorf("rule %d spec = %+v, want the live claim's immutable spec %s/%s", i, patch.Spec, want.IP, want.MAC)
		}
		if got := patch.Metadata.Annotations[addressOriginAnnotation]; got != addressOriginRestored {
			t.Errorf("rule %d %s = %q, want %q kept through the update", i, addressOriginAnnotation, got, addressOriginRestored)
		}
	}
}

// A claim whose address the backed-up values pinned (networks[].ip) is the
// user's: the restored values name it again and the chart must keep guarding
// it, so the restore leaves it without the mark, whether Velero creates the claim or
// updates a live one. The unpinned claim next to it is marked either way.
func TestCreateResourceModifiersConfigMap_PinnedClaimGetsNoMark(t *testing.T) {
	ns := "tenant-root"
	pinned := secondaryClaim
	pinned.Pinned = true
	for _, tc := range []struct {
		name string
		live bool
	}{{"created", false}, {"updated", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var live []runtime.Object
			if tc.live {
				for _, c := range []struct {
					want    portClaimResource
					network string
				}{{primaryClaim, "front"}, {pinned, "back"}} {
					pc := testPortClaim(ns, c.want.Name, "vm-instance-test", c.network, c.want.IP, c.want.MAC)
					_ = unstructured.SetNestedField(pc.Object, c.want.IP, "spec", "ip")
					_ = unstructured.SetNestedField(pc.Object, c.want.MAC, "spec", "mac")
					live = append(live, pc)
				}
			}
			r := newPortClaimRestoreReconciler(t, live...)
			cm, err := r.createResourceModifiersConfigMap(context.Background(), makeTestRestoreJob(ns, "rj"),
				makeTestBackup(ns, "test", vmInstanceKind), makePortClaimUR(primaryClaim, pinned),
				restoreTarget{Namespace: ns, AppName: "test", AppKind: vmInstanceKind}, RestoreOptions{})
			if err != nil {
				t.Fatalf("createResourceModifiersConfigMap: %v", err)
			}
			rules := portClaimRules(modifierRules(t, cm))
			if len(rules) != 2 {
				t.Fatalf("got %d PortClaim rules, want 2: %+v", len(rules), rules)
			}
			if got := portClaimPatch(t, rules[0]).Metadata.Annotations[addressOriginAnnotation]; got != addressOriginRestored {
				t.Errorf("unpinned claim %s = %q, want %q", addressOriginAnnotation, got, addressOriginRestored)
			}
			patch := portClaimPatch(t, rules[1])
			// A null in the merge patch also drops the mark a backed-up claim
			// carries from a restore made before the user pinned the address.
			if got, ok := patch.Metadata.Annotations[addressOriginAnnotation]; !ok || got != nil {
				t.Errorf("pinned claim patch annotations = %v, want %s removed", patch.Metadata.Annotations, addressOriginAnnotation)
			}
			if patch.Spec.IP != pinned.IP || patch.Spec.MAC != pinned.MAC {
				t.Errorf("pinned claim spec = %+v, want %s/%s", patch.Spec, pinned.IP, pinned.MAC)
			}
		})
	}
}

// A VM in a VPC names its pod network in spec.primaryNetwork, and networks
// lists only the additional interfaces. Both identities are recorded, also for
// a VM that has the pod network alone.
func TestCollectPortClaims_PrimaryNetwork(t *testing.T) {
	ns := "tenant-root"
	release := vmNamePrefix + "test"
	front := testPortClaim(ns, release, release, "front", "10.0.0.5", "02:00:00:00:00:01")
	back := testPortClaim(ns, release+".back", release, "back", "10.1.0.7", "02:00:00:00:00:02")
	wantFront := portClaimResource{Name: release, Network: "front", IP: "10.0.0.5", MAC: "02:00:00:00:00:01"}
	wantBack := portClaimResource{Name: release + ".back", Network: "back", IP: "10.1.0.7", MAC: "02:00:00:00:00:02"}
	pinned := wantFront
	pinned.Pinned = true

	for _, tc := range []struct {
		name     string
		primary  map[string]any
		networks []string
		want     []portClaimResource
	}{
		{"primary and additional", map[string]any{"name": "front"}, []string{"back"}, []portClaimResource{wantFront, wantBack}},
		{"primary alone", map[string]any{"name": "front"}, nil, []portClaimResource{wantFront}},
		{"primary with a pinned address", map[string]any{"name": "front", "ip": "10.0.0.5"}, nil, []portClaimResource{pinned}},
		{"empty primary", map[string]any{}, []string{"back"}, []portClaimResource{wantBack}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testVMInstance(ns, "test", tc.networks...)
			_ = unstructured.SetNestedMap(app.Object, tc.primary, "spec", "primaryNetwork")
			r := &BackupJobReconciler{Interface: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), portClaimListKinds(), front.DeepCopy(), back.DeepCopy())}
			got, err := r.collectPortClaims(context.Background(), app, ns)
			if err != nil {
				t.Fatalf("collectPortClaims: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("collectPortClaims = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A further address on an interface is a child claim in the same VPC as its
// parent. It never stands in for the interface's own claim, whichever of the
// two the list returns last.
func TestCollectPortClaims_SkipsChildClaims(t *testing.T) {
	ns := "tenant-root"
	release := vmNamePrefix + "test"
	parent := testPortClaim(ns, release, release, "front", "10.0.0.5", "02:00:00:00:00:01")
	child := testPortClaim(ns, release+".front.web", release, "front", "10.0.0.6", "02:00:00:00:00:01")
	_ = unstructured.SetNestedField(child.Object, "10.0.0.6", "spec", "ip")
	_ = unstructured.SetNestedField(child.Object, release, "spec", "parentRef", "name")
	want := []portClaimResource{{Name: release, Network: "front", IP: "10.0.0.5", MAC: "02:00:00:00:00:01"}}

	for _, items := range [][]unstructured.Unstructured{{*parent, *child}, {*child, *parent}} {
		dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), portClaimListKinds())
		dc.PrependReactor("list", "portclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
			list := &unstructured.UnstructuredList{Items: items}
			list.SetAPIVersion("sdn.cozystack.io/v1alpha1")
			list.SetKind("PortClaimList")
			return true, list, nil
		})
		r := &BackupJobReconciler{Interface: dc}
		got, err := r.collectPortClaims(context.Background(), testVMInstance(ns, "test", "front"), ns)
		if err != nil {
			t.Fatalf("collectPortClaims: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s listed last: collectPortClaims = %+v, want %+v", items[1].GetName(), got, want)
		}
	}
}

// A copy goes to another namespace, and a backed-up claim names the source's
// VPC and may hold the source's address in its spec. The copy restores no
// claims and leaves them to the chart; an in-place restore keeps them.
func TestCreateVeleroRestore_CopyLeavesPortClaimsOut(t *testing.T) {
	ns := "tenant-root"
	for _, tc := range []struct {
		name         string
		target       restoreTarget
		wantIncluded []string
		wantExcluded []string
	}{
		{
			name:         "copy",
			target:       restoreTarget{Namespace: "tenant-copy", AppName: "new", AppKind: vmInstanceKind, IsCopy: true, IsRenamed: true},
			wantIncluded: []string{"virtualmachines.kubevirt.io", "secrets"},
			wantExcluded: []string{"datavolumes.cdi.kubevirt.io", portClaimGroupResource},
		},
		{
			name:         "in place",
			target:       restoreTarget{Namespace: ns, AppName: "test", AppKind: vmInstanceKind},
			wantIncluded: []string{"virtualmachines.kubevirt.io", portClaimGroupResource, "secrets"},
			wantExcluded: []string{"datavolumes.cdi.kubevirt.io"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := vmDiskTestScheme()
			c := clientfake.NewClientBuilder().WithScheme(s).Build()
			r := &RestoreJobReconciler{
				Client: c, Scheme: s, Recorder: record.NewFakeRecorder(10),
				Interface: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), portClaimListKinds()),
			}
			strategy := &strategyv1alpha1.Velero{
				ObjectMeta: metav1.ObjectMeta{Name: "s"},
				Spec: strategyv1alpha1.VeleroSpec{Template: strategyv1alpha1.VeleroTemplate{RestoreSpec: &velerov1.RestoreSpec{
					IncludedResources: []string{"virtualmachines.kubevirt.io", portClaimGroupResource, "secrets"},
					ExcludedResources: []string{"datavolumes.cdi.kubevirt.io"},
				}}},
			}
			if err := r.createVeleroRestore(context.Background(), makeTestRestoreJob(ns, "rj"), makeTestBackup(ns, "test", vmInstanceKind),
				strategy, "velero-bk", makePortClaimUR(primaryClaim), tc.target, RestoreOptions{}); err != nil {
				t.Fatalf("createVeleroRestore: %v", err)
			}
			restores := &velerov1.RestoreList{}
			if err := c.List(context.Background(), restores, client.InNamespace(veleroNamespace)); err != nil || len(restores.Items) != 1 {
				t.Fatalf("list Velero Restores: %v (%d items)", err, len(restores.Items))
			}
			spec := restores.Items[0].Spec
			if !reflect.DeepEqual(spec.IncludedResources, tc.wantIncluded) {
				t.Errorf("includedResources = %v, want %v", spec.IncludedResources, tc.wantIncluded)
			}
			if !reflect.DeepEqual(spec.ExcludedResources, tc.wantExcluded) {
				t.Errorf("excludedResources = %v, want %v", spec.ExcludedResources, tc.wantExcluded)
			}
		})
	}
}
