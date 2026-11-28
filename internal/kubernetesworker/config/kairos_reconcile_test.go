package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cozystack/cozystack/internal/kubernetesworker/rendertest"
	"sigs.k8s.io/yaml"
)

// The kairos-reconcile Job builds a pool's KairosConfigTemplate from a
// ConfigMap by replacing two reserved markers, so no tenant value is ever shell
// text or rewritten. These run the rendered Job script against the rendered
// ConfigMap with a stand-in kubectl. A Kairos pool reads its WorkerClass with
// lookup, which only helm-unittest can fake, so the Job is rendered through a
// snapshot.

const kairosReconcileSuite = `suite: kairos reconcile job
templates:
  - templates/kairos-reconcile-job.yaml
release:
  name: kubernetes-nodes-myk8s-md0
  namespace: tenant-test
tests:
  - it: renders
    set:
      cluster: myk8s
      version: "v1.35"
      workerClassName: acme-kairos
      instanceType: ""
      resources: {cpu: "2", memory: 4Gi}
      diskSize: 30Gi
      storageClass: replicated
      _cluster: {cluster-domain: cozy.local}
%EXTRA%
    kubernetesProvider:
      scheme:
        "cozystack.io/v1alpha1/WorkerClass":
          gvr: {group: cozystack.io, version: v1alpha1, resource: workerclasses}
          namespaced: false
      objects:
        - kind: WorkerClass
          apiVersion: cozystack.io/v1alpha1
          metadata: {name: acme-kairos}
          spec:
            bootstrap: kairos
            image:
              kubernetesVersion: v1.35.2
              reference: registry.example.com/kairos/worker@sha256:1111111111111111111111111111111111111111111111111111111111111111
    asserts:
      - matchSnapshot: {}
`

type reconcileJob struct{ dir, script string }

// renderReconcileJob renders the Job for a pool with the extra values (YAML
// lines under set:, indented six spaces) and writes its spec ConfigMap where
// the script reads it.
func renderReconcileJob(t *testing.T, extra string) reconcileJob {
	t.Helper()
	rendertest.Require(t, "sh")
	documents := rendertest.Suite(t, "../../../packages/apps/kubernetes-nodes", strings.Replace(kairosReconcileSuite, "%EXTRA%", extra, 1))["renders"]
	job := reconcileJob{dir: t.TempDir()}
	for _, doc := range documents {
		var object struct {
			Kind string            `json:"kind"`
			Data map[string]string `json:"data"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Command []string `json:"command"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal([]byte(doc), &object); err != nil {
			t.Fatal(err)
		}
		switch object.Kind {
		case "ConfigMap":
			if err := os.MkdirAll(filepath.Join(job.dir, "kct"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(job.dir, "kct", "spec.yaml"), []byte(object.Data["spec.yaml"]), 0o644); err != nil {
				t.Fatal(err)
			}
		case "Job":
			job.script = strings.ReplaceAll(object.Spec.Template.Spec.Containers[0].Command[2], "/kct/spec.yaml", filepath.Join(job.dir, "kct", "spec.yaml"))
		}
	}
	if job.script == "" {
		t.Fatal("no reconcile Job rendered")
	}
	if err := os.MkdirAll(filepath.Join(job.dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	return job
}

// stub writes an executable stand-in for a command the script runs.
func (j reconcileJob) stub(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(j.dir, "bin", name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// kubectl answers the script's reads; cases are shell case patterns in order.
func (j reconcileJob) kubectl(t *testing.T, cases ...string) {
	t.Helper()
	j.stub(t, "kubectl", "case \"$*\" in\n"+strings.Join(cases, "\n")+"\nesac\n")
}

func (j reconcileJob) run() (string, error) {
	cmd := exec.Command("sh", "-ec", j.script)
	cmd.Dir = j.dir
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(j.dir, "bin")+":"+os.Getenv("PATH"), "RELEASE=kubernetes-myk8s", "NS=tenant-test", "GROUP_NAME=md0", "KCT_NAME=kct-test")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (j reconcileJob) applied(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(j.dir, "applied.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var template map[string]any
	if err = yaml.Unmarshal(raw, &template); err != nil {
		t.Fatal(err)
	}
	return template
}

func (j reconcileJob) appliedNothing() bool {
	_, err := os.Stat(filepath.Join(j.dir, "applied.yaml"))
	return os.IsNotExist(err)
}

func fileContent(template map[string]any, path string) string {
	spec := template["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	for _, file := range spec["files"].([]any) {
		if entry := file.(map[string]any); entry["path"] == path {
			return entry["content"].(string)
		}
	}
	return ""
}

func hasLine(content, line string) bool {
	for _, l := range strings.Split(content, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

func readyAddresses(j reconcileJob) []string {
	return []string{
		`  *cozystack*vpc*) ;;`,
		`  *"get svc kube-dns"*) echo 10.96.0.10 ;;`,
		`  *"get svc"*) echo 10.96.7.7 ;;`,
		`  *kamajicontrolplane*) echo kcp-uid ;;`,
		`  *apply*) cat > "` + j.dir + `/applied.yaml" ;;`,
	}
}

func TestAHostileTenantValueReachesTheTemplateAsData(t *testing.T) {
	const key = `ssh-ed25519 AAAA a$HOME b` + "`touch PWNED`" + ` $(touch PWNED) c\d "q" ${NS} $SVC_IP ${COREDNS_IP} ${RELEASE}`
	quoted, err := yaml.Marshal([]string{key})
	if err != nil {
		t.Fatal(err)
	}
	job := renderReconcileJob(t, "      sshKeys:\n"+indent(string(quoted), "        "))
	job.kubectl(t, readyAddresses(job)...)
	if out, err := job.run(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(job.dir, "PWNED")); err == nil {
		t.Fatal("a tenant value ran as a command")
	}
	applied := job.applied(t)
	spec := applied["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	meta := applied["metadata"].(map[string]any)
	if spec["sshPublicKey"] != key {
		t.Errorf("sshPublicKey = %q", spec["sshPublicKey"])
	}
	if meta["name"] != "kct-test" || meta["ownerReferences"].([]any)[0].(map[string]any)["uid"] != "kcp-uid" {
		t.Errorf("metadata = %v", meta)
	}
	if spec["serverAddress"] != "https://kubernetes-myk8s.tenant-test.svc:6443" {
		t.Errorf("serverAddress = %v", spec["serverAddress"])
	}
	if !hasLine(fileContent(applied, "/etc/hosts"), "10.96.7.7 kubernetes-myk8s.tenant-test.svc kubernetes-myk8s.tenant-test.svc.cluster.local") {
		t.Errorf("/etc/hosts = %q", fileContent(applied, "/etc/hosts"))
	}
	if !hasLine(fileContent(applied, "/etc/systemd/resolved.conf.d/cozystack.conf"), "DNS=10.96.0.10") {
		t.Errorf("resolved.conf = %q", fileContent(applied, "/etc/systemd/resolved.conf.d/cozystack.conf"))
	}
}

// The template spec reaches kubectl through a pipe, and the Job's sh has no
// pipefail, so a failing substitution would hand kubectl a template without its
// spec and the Job would still succeed. It has to fail before kubectl runs.
func TestAFailingSubstitutionFailsTheJobBeforeAnythingIsApplied(t *testing.T) {
	job := renderReconcileJob(t, "")
	job.kubectl(t, readyAddresses(job)...)
	job.stub(t, "sed", "exit 1\n")
	if _, err := job.run(); err == nil {
		t.Fatal("the Job succeeded")
	}
	if !job.appliedNothing() {
		t.Fatal("the Job applied a template")
	}
}

func TestTheJobAppliesNothingWhileARuntimeAddressIsMissing(t *testing.T) {
	job := renderReconcileJob(t, "")
	job.stub(t, "sleep", "exit 0\n")
	for _, missing := range []string{"svc", "coredns", "kcp"} {
		t.Run(missing, func(t *testing.T) {
			_ = os.Remove(filepath.Join(job.dir, "applied.yaml"))
			answer := func(what, value string) string {
				if what == missing {
					return ""
				}
				return "echo " + value
			}
			job.kubectl(t,
				`  *cozystack*vpc*) ;;`,
				`  *"get svc kube-dns"*) `+answer("coredns", "10.96.0.10")+` ;;`,
				`  *"get svc"*) `+answer("svc", "10.96.7.7")+` ;;`,
				`  *kamajicontrolplane*) `+answer("kcp", "kcp-uid")+` ;;`,
				`  *apply*) cat > "`+job.dir+`/applied.yaml" ;;`)
			out, err := job.run()
			if err == nil || !job.appliedNothing() || !strings.Contains(out, "inputs not ready") {
				t.Fatalf("err=%v applied=%v\n%s", err, !job.appliedNothing(), out)
			}
		})
	}
}

func TestTheJobAppliesNothingWhenARuntimeAddressIsNotAnIP(t *testing.T) {
	job := renderReconcileJob(t, "")
	for _, bad := range []string{"svc", "coredns"} {
		t.Run(bad, func(t *testing.T) {
			_ = os.Remove(filepath.Join(job.dir, "applied.yaml"))
			answer := func(what, value string) string {
				if what == bad {
					return value + "x"
				}
				return value
			}
			job.kubectl(t,
				`  *cozystack*vpc*) ;;`,
				`  *"get svc kube-dns"*) echo `+answer("coredns", "10.96.0.10")+` ;;`,
				`  *"get svc"*) echo `+answer("svc", "10.96.7.7")+` ;;`,
				`  *kamajicontrolplane*) echo kcp-uid ;;`,
				`  *apply*) cat > "`+job.dir+`/applied.yaml" ;;`)
			out, err := job.run()
			if err == nil || !job.appliedNothing() || !strings.Contains(out, "not an IP address") {
				t.Fatalf("err=%v applied=%v\n%s", err, !job.appliedNothing(), out)
			}
		})
	}
}

// Inside a cozyplane VPC the workers reach the apiserver by the VIP the VPC
// resolver answers with, not by the ClusterIP, and the tenant's own endpoint
// has to advertise that VIP too.
func TestAPoolInsideAVPCWritesTheAPIServerVIPAndAdvertisesIt(t *testing.T) {
	job := renderReconcileJob(t, "      network: {name: myvpc}\n    capabilities:\n      apiVersions: [sdn.cozystack.io/v1alpha1/VPC]")
	job.stub(t, "sleep", "exit 0\n")
	for _, parent := range []string{"virtualprivatecloud-myvpc", ""} {
		t.Run("parent="+parent, func(t *testing.T) {
			_ = os.Remove(filepath.Join(job.dir, "applied.yaml"))
			_ = os.Remove(filepath.Join(job.dir, "patched"))
			job.kubectl(t,
				`  *cozystack*vpc*) echo "`+parent+`" ;;`,
				`  *status.phase*) echo Succeeded ;;`,
				`  *terminated.message*) echo 10.200.0.5 ;;`,
				`  *"patch kamajicontrolplane"*) echo "$*" >> "`+job.dir+`/patched" ;;`,
				`  *"get svc kube-dns"*) echo 10.96.0.10 ;;`,
				`  *"get svc"*) echo 10.96.7.7 ;;`,
				`  *kamajicontrolplane*) echo kcp-uid ;;`,
				`  *server-side*) cat > "`+job.dir+`/applied.yaml" ;;`,
				`  *apply*) cat > /dev/null ;;`)
			out, err := job.run()
			if parent == "" {
				if err == nil || !job.appliedNothing() || !strings.Contains(out, "must match the parent") {
					t.Fatalf("a VPC pool joined a control plane outside the VPC: err=%v\n%s", err, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if !hasLine(fileContent(job.applied(t), "/etc/hosts"), "10.200.0.5 kubernetes-myk8s.tenant-test.svc kubernetes-myk8s.tenant-test.svc.cluster.local") {
				t.Errorf("/etc/hosts = %q", fileContent(job.applied(t), "/etc/hosts"))
			}
			patched, _ := os.ReadFile(filepath.Join(job.dir, "patched"))
			if !strings.Contains(string(patched), `"advertiseAddress":"10.200.0.5"`) {
				t.Errorf("patched = %q", patched)
			}
		})
	}
}

func indent(text, prefix string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n")
}
