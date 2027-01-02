// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

func jsonValues(t *testing.T, raw string) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return out
}

// legacyVMValues are values a VMInstance could be backed up with before the
// keys were renamed. pod is the VPC of its pod interface.
var legacyVMValues = []struct{ name, values, pod string }{
	{"v1.8 VPC with a route table", `{"cpu":2,"networks":[{"name":"front"}],"routeTable":"via-fw"}`, "front"},
	{"older subnets", `{"networks":[],"subnets":[{"name":"front"}]}`, "front"},
	{"address and groups on the first network", `{"networks":[{"name":"front","ip":"10.0.0.5","securityGroups":["web"],"extraAddresses":[]},{"name":"back","ip":""}]}`, "front"},
	{"primaryNetwork beside further networks", `{"primaryNetwork":{"name":"front","ip":"10.0.0.5","securityGroups":["web"],"extraAddresses":[{"name":"vip"}]},"networks":[{"name":"back","ip":"10.1.0.5"}]}`, "front"},
	{"primaryNetwork without a name", `{"primaryNetwork":{"name":"","ip":"10.0.0.5"},"networks":[{"name":"front"}]}`, "front"},
	{"additional network of a VM on the default one", `{"networks":[{"name":"back","securityGroups":["db"]}]}`, ""},
	{"entries that are no objects", `{"networks":["front",{"name":"back"},{}]}`, ""},
	{"blank new keys", `{"networks":[{"name":"front"}],"primaryInterface":{},"additionalInterfaces":[]}`, "front"},
	{"only a route table", `{"routeTable":"via-fw"}`, ""},
}

// The restore and the migration must give a VM the same values, whichever of
// them gets to it. The migration's own jq program is run here.
func TestMoveLegacyNetworkValues_MatchesMigration73(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	script, err := os.ReadFile("../../packages/core/platform/images/migrations/migrations/73")
	if err != nil {
		t.Fatal(err)
	}
	_, program, found := strings.Cut(string(script), "RELEASES_JQ='")
	program, _, closed := strings.Cut(program, "'")
	if !found || !closed {
		t.Fatal("migration 73 has no RELEASES_JQ program")
	}
	migrated := func(t *testing.T, values, call string, args ...string) map[string]any {
		t.Helper()
		args = append([]string{"-c", "--arg", "refusal", ""}, args...)
		cmd := exec.Command("jq", append(args, program+"\n"+call)...)
		cmd.Stdin = strings.NewReader(values)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("jq: %v: %s", err, stderr.String())
		}
		return jsonValues(t, string(out))
	}
	check := func(t *testing.T, got map[string]any, refusal string, want map[string]any) {
		t.Helper()
		if refusal != "" {
			t.Fatalf("refused: %s", refusal)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("restore gives  %v\nmigration gives %v", got, want)
		}
	}

	for _, tc := range legacyVMValues {
		pinned := ""
		if tc.pod != "" {
			pinned = vpcNamePrefix + tc.pod
		}
		t.Run("cozyplane/"+tc.name, func(t *testing.T) {
			got, refusal := moveLegacyNetworkValues(vmInstanceKind, jsonValues(t, tc.values), true, podNetwork{Known: true, VPC: pinned})
			check(t, got, refusal, migrated(t, tc.values, "moved_vm(true; $pinned)", "--arg", "pinned", pinned))
		})
		t.Run("kube-ovn/"+tc.name, func(t *testing.T) {
			got, refusal := moveLegacyNetworkValues(vmInstanceKind, jsonValues(t, tc.values), false, podNetwork{})
			check(t, got, refusal, migrated(t, tc.values, `moved_vm(false; "")`))
		})
	}
	for _, tc := range []struct{ kind, values string }{
		{kubernetesAppKind, `{"version":"v1.33","network":{"name":"front","securityGroups":["web"]}}`},
		{kubernetesNodesAppKind, `{"minReplicas":1,"network":{"name":"front","securityGroups":[]},"routeTable":"via-fw"}`},
		{kubernetesNodesAppKind, `{"network":{"name":"","securityGroups":null},"routeTable":"via-fw"}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			got, refusal := moveLegacyNetworkValues(tc.kind, jsonValues(t, tc.values), true, podNetwork{})
			check(t, got, refusal, migrated(t, tc.values, "moved_cluster"))
		})
	}
}

func TestMoveLegacyNetworkValues_LeavesAlone(t *testing.T) {
	for _, tc := range []struct {
		name, kind, values, refusal string
		cozyplane                   bool
	}{
		{name: "current values", kind: vmInstanceKind, values: `{"primaryInterface":{"vpc":{"name":"front"}}}`, cozyplane: true},
		{name: "blank old keys", kind: vmInstanceKind, values: `{"networks":[],"primaryNetwork":{},"routeTable":""}`, cozyplane: true},
		{name: "another kind", kind: "Postgres", values: `{"network":{"name":"front"}}`},
		{name: "unknown pod interface", kind: vmInstanceKind, values: `{"networks":[{"name":"front"}]}`, cozyplane: true, refusal: `network "front"`},
		{name: "old and new VM keys", kind: vmInstanceKind, values: `{"networks":[{"name":"a"}],"primaryInterface":{"vpc":{"name":"b"}}}`, refusal: "networks, primaryInterface together"},
		{name: "old and new cluster keys", kind: kubernetesAppKind, values: `{"network":{"name":"a"},"vpc":{"name":"b"}}`, refusal: "network, vpc together"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			moved, refusal := moveLegacyNetworkValues(tc.kind, jsonValues(t, tc.values), tc.cozyplane, podNetwork{})
			if moved != nil {
				t.Errorf("values moved: %v", moved)
			}
			if (tc.refusal == "") != (refusal == "") || !strings.Contains(refusal, tc.refusal) {
				t.Errorf("refusal = %q, want %q", refusal, tc.refusal)
			}
		})
	}
}

func vpcRESTMapper(served bool) meta.RESTMapper {
	gv := schema.GroupVersion{Group: vpcGroupKind.Group, Version: "v1alpha1"}
	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
	if served {
		m.Add(gv.WithKind(vpcGroupKind.Kind), meta.RESTScopeNamespace)
	}
	return m
}

type failingRESTMapper struct{ meta.RESTMapper }

func (failingRESTMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, errors.New("the server is currently unable to handle the request")
}

func releaseWithValues(t *testing.T, ns, name, values string) *unstructured.Unstructured {
	t.Helper()
	hr := suspendedHelmRelease(ns, name, true)
	if err := unstructured.SetNestedMap(hr.Object, jsonValues(t, values), "spec", "values"); err != nil {
		t.Fatal(err)
	}
	return hr
}

// restoredVM is a VirtualMachine as the vm-instance chart rendered it, with the
// given annotations on its template.
func restoredVM(ns, name string, annotations map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachine",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec":       map[string]any{"template": map[string]any{"metadata": map[string]any{"annotations": annotations}}},
	}}
}

// A backup from before the keys were renamed is restored into the instance it
// was taken from, into another namespace, and there under another name. The
// moved values are in place before the release is asked to upgrade.
func TestReconcileVeleroRestore_MovesLegacyValues(t *testing.T) {
	const old = `{"runStrategy":"Always","networks":[{"name":"front","securityGroups":["web"]}],"routeTable":"via-fw"}`
	const inVPC = `{"runStrategy":"Always","primaryInterface":{"vpc":{"name":"front","securityGroups":["web"],"routeTable":"via-fw"}}}`
	v18 := map[string]any{podVPCAnnotation: "virtualprivatecloud-front", portClaimAnnotation: "vm-instance-a"}

	for _, tc := range []struct {
		name      string
		cozyplane bool
		values    string
		claims    []portClaimResource
		vm        map[string]any
		want      string
		refused   bool
	}{
		{name: "cozyplane, claim recorded", cozyplane: true, values: old,
			claims: []portClaimResource{{Name: "vm-instance-a", Network: "front", IP: "10.0.0.5"}}, want: inVPC},
		{name: "cozyplane, v1.8 backup without claims", cozyplane: true, values: old, vm: v18, want: inVPC},
		{name: "cozyplane, pod interface on the default network", cozyplane: true,
			values: `{"networks":[{"name":"back"}]}`,
			claims: []portClaimResource{{Name: "vm-instance-a.back", Network: "back", IP: "10.1.0.5"}},
			vm:     map[string]any{portClaimAnnotation: "vm-instance-a"},
			want:   `{"additionalInterfaces":[{"vpc":{"name":"back"}}]}`},
		{name: "cozyplane, nothing tells the pod interface", cozyplane: true, values: old, vm: map[string]any{}, want: old, refused: true},
		{name: "cozyplane, no VirtualMachine", cozyplane: true, values: old, want: old, refused: true},
		{name: "kube-ovn", values: `{"networks":[{"name":"front"},{"name":"back"}]}`,
			want: `{"additionalInterfaces":[{"networkAttachment":"front"},{"networkAttachment":"back"}]}`},
		{name: "current values", cozyplane: true, values: inVPC, want: inVPC},
	} {
		for _, target := range []struct{ name, namespace, app string }{
			{name: "in place", namespace: resumeTestNS, app: "a"},
			{name: "copy", namespace: "tenant-copy", app: "a"},
			{name: "renamed copy", namespace: "tenant-copy", app: "b"},
		} {
			t.Run(tc.name+"/"+target.name, func(t *testing.T) {
				ctx := context.Background()
				objs := []*unstructured.Unstructured{asRestored(releaseWithValues(t, target.namespace, "vm-instance-a", tc.values))}
				if tc.vm != nil {
					objs = append(objs, asRestored(restoredVM(target.namespace, "vm-instance-a", tc.vm)))
				}
				f := newResumeFixture(t, vmInstanceKind, "a", nil, time.Minute, objs...)
				f.r.RESTMapper = vpcRESTMapper(tc.cozyplane)
				recorded := vmInstanceResources{PortClaims: tc.claims}
				if target.app != "a" {
					// A rename needs to know the disks.
					recorded.DataVolumes = []backupsv1alpha1.DataVolumeResource{{DataVolumeName: "vm-disk-sys", ApplicationName: "sys"}}
					dv := renameObject(dataVolumeGVR, "DataVolume", "vm-disk-sys")
					dv.SetNamespace(target.namespace)
					if _, err := f.dyn.Resource(dataVolumeGVR).Namespace(target.namespace).Create(ctx, dv, metav1.CreateOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				ur, err := marshalUnderlyingResources(recorded)
				if err != nil {
					t.Fatal(err)
				}
				f.backup.Status.UnderlyingResources = ur
				if target.namespace != resumeTestNS {
					ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target.namespace, Labels: map[string]string{tenantSubtreeLabelPrefix + resumeTestNS: ""}}}
					if err := f.c.Create(ctx, ns); err != nil {
						t.Fatal(err)
					}
					rj := &backupsv1alpha1.RestoreJob{}
					if err := f.c.Get(ctx, client.ObjectKey{Namespace: resumeTestNS, Name: "rj"}, rj); err != nil {
						t.Fatal(err)
					}
					rj.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"targetNamespace":"` + target.namespace + `"}`)}
					rj.Spec.TargetApplicationRef = &corev1.TypedLocalObjectReference{Kind: vmInstanceKind, Name: target.app}
					if err := f.c.Update(ctx, rj); err != nil {
						t.Fatal(err)
					}
				}

				rj := f.reconcile()
				if target.app != "a" {
					// A rename first waits for the old release, then for its VM.
					f.reconcile()
					rj = f.reconcile()
				}
				hr, err := f.dyn.Resource(helmReleaseGVR).Namespace(target.namespace).Get(ctx, vmNamePrefix+target.app, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get the restored release: %v (RestoreJob: %+v)", err, rj.Status)
				}
				got, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
				if want := jsonValues(t, tc.want); !reflect.DeepEqual(got, want) {
					t.Errorf("values = %v, want %v", got, want)
				}
				if suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend"); suspended || hr.GetAnnotations()["reconcile.fluxcd.io/forceAt"] != "rj-uid" {
					t.Errorf("the release is not resumed and forced")
				}
				if !tc.refused {
					if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
						t.Errorf("phase = %s (%s), want Running until the release is Ready", rj.Status.Phase, rj.Status.Message)
					}
					return
				}
				if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, `network "front" is that of the VM's pod interface`) {
					t.Errorf("phase = %s, message = %q, want a refusal naming the network", rj.Status.Phase, rj.Status.Message)
				}
			})
		}
	}
}

// An API server that does not answer is not a cluster without cozyplane: the
// VPCs would become NetworkAttachmentDefinitions.
func TestReconcileVeleroRestore_WaitsForDiscoveryToMoveValues(t *testing.T) {
	const old = `{"networks":[{"name":"front"}]}`
	f := newResumeFixture(t, vmInstanceKind, "a", nil, time.Minute, releaseWithValues(t, resumeTestNS, "vm-instance-a", old))
	f.r.RESTMapper = failingRESTMapper{}
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase = %s (%s), want Running", rj.Status.Phase, rj.Status.Message)
	}
	hr, err := f.dyn.Resource(helmReleaseGVR).Namespace(resumeTestNS).Get(context.Background(), "vm-instance-a", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedMap(hr.Object, "spec", "values"); !reflect.DeepEqual(got, jsonValues(t, old)) {
		t.Errorf("values = %v, want them untouched", got)
	}
	if suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend"); !suspended {
		t.Error("the release is resumed with values its chart refuses")
	}
}

func k8sBackupWithLegacyValues(clusterValues string) *backupsv1alpha1.Backup {
	backup := k8sBackupOfDeletedCluster()
	backup.Spec.DriverMetadata[kubernetesHelmReleasesMetaKey] = `[` +
		`{"apiVersion":"helm.toolkit.fluxcd.io/v2","kind":"HelmRelease","metadata":{"name":"kubernetes-gone","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},"spec":{"values":` + clusterValues + `}},` +
		`{"apiVersion":"helm.toolkit.fluxcd.io/v2","kind":"HelmRelease","metadata":{"name":"kubernetes-nodes-gone-md0"},"spec":{"chartRef":{"name":"cozystack-kubernetes-nodes-application-kubevirt-kubernetes-nodes"},"values":{"network":{"name":"front","securityGroups":[]},"routeTable":"via-fw"}}}]`
	return backup
}

func TestReconcileKubernetesRestoreRecreateMovesLegacyValues(t *testing.T) {
	run := newK8sRestoreRun(t, `{"etcd":false}`, k8sBackupWithLegacyValues(`{"version":"v1.33","network":{"name":"front","securityGroups":["web"]}}`))
	run.verifyAndCapture(false)
	run.step() // secrets
	run.finishVeleroRestore(velerov1.RestorePhaseCompleted)
	run.step()
	run.step() // volumes
	run.finishVeleroRestore(velerov1.RestorePhaseCompleted)
	run.step()
	run.step() // releases
	if got := run.get(); got.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("rebuild not succeeded: %+v", got.Status)
	}
	for name, want := range map[string]string{
		"kubernetes-gone":           `{"version":"v1.33","vpc":{"name":"front","securityGroups":["web"]}}`,
		"kubernetes-nodes-gone-md0": `{"vpc":{"name":"front","securityGroups":[],"routeTable":"via-fw"}}`,
	} {
		got, _, _ := unstructured.NestedMap(run.obj(helmReleaseGVR, name).Object, "spec", "values")
		if !reflect.DeepEqual(got, jsonValues(t, want)) {
			t.Errorf("%s values = %v, want %s", name, got, want)
		}
	}
}

// Both keys set: refused before anything is restored.
func TestReconcileKubernetesRestoreRecreateRefusesAmbiguousValues(t *testing.T) {
	run := newK8sRestoreRun(t, `{"etcd":false}`, k8sBackupWithLegacyValues(`{"network":{"name":"a"},"vpc":{"name":"b"}}`))
	run.verifyAndCapture(false)
	run.step()
	got := run.get()
	if got.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(got.Status.Message, "network, vpc together") {
		t.Fatalf("phase = %s, message = %q", got.Status.Phase, got.Status.Message)
	}
	restores := &velerov1.RestoreList{}
	if err := run.env.client.List(context.Background(), restores); err != nil || len(restores.Items) != 0 {
		t.Fatalf("%d Velero restores were started (%v)", len(restores.Items), err)
	}
}
