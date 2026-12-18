# Chainsaw E2E tests

The Cozystack E2E app suite, written for [Kyverno Chainsaw](https://github.com/kyverno/chainsaw) — a declarative, Kubernetes-native E2E test framework (CNCF, part of the Kyverno project; successor to KUTTL).

This directory replaces the per-app BATS suite that used to live in `hack/e2e-apps/*.bats`. The CI `e2e` job runs every suite under `hack/e2e-chainsaw/` through `hack/e2e-chainsaw-run.sh` after `make install-cozystack`; cluster bootstrap (`hack/e2e-prepare-cluster-container.bats`, `hack/e2e-install-cozystack.bats`) and the OpenAPI checks (`hack/e2e-test-openapi.bats`) remain BATS.

## Layout

```
hack/e2e-chainsaw/
├── .chainsaw.yaml          # global Configuration (namespace, timeouts, JUnit report)
├── _lib/                   # shell reused by the script-heavy suites
│   ├── run-kubernetes.sh   #   tenant Kubernetes bringup + LB/NFS/ouroboros checks
│   └── remediation-guard.sh
├── <app>/
│   ├── chainsaw-test.yaml  # one or more Test definitions
│   └── <app>.yaml          # the manifests the test applies
└── ...
```

A suite is a directory directly under `hack/e2e-chainsaw/` in or below which Chainsaw finds a Test. Three layouts do that, and the selector (`hack/select-e2e.sh`) and the leak-guard allowlist both recognise the same three:

- `chainsaw-test.yaml`, the usual one, or `chainsaw-test.yml` when the `.yaml` is absent;
- numbered step files such as `01-install.yaml`, which Chainsaw turns into a Test on its own when neither of the above exists;
- either of those in a subdirectory of the suite, since Chainsaw walks every subdirectory of the directory it is handed.

A parked `chainsaw-test.yaml.disabled` is none of these: the directory is then not a suite, is selected by nothing and cannot be allowlisted.

Suites: `postgres`, `bucket`, `mariadb`, `mongodb`, `redis`, `valkey`, `qdrant`, `clickhouse`, `kafka`, `kafka-metadata`, `rabbitmq`, `etcd`, `openbao`, `harbor`, `foundationdb`, `external-dns`, `kuberture`, `vminstance`, `gateway`, `opensearch`, `monitoring`, `kubernetes-latest`, `kubernetes-previous`, `securitygroup`, `seaweedfs`, `computeplane`, `observability-proxy`. `kubernetes-proxmox` is parked as `chainsaw-test.yaml.disabled` and runs only in `.github/workflows/e2e-proxmox.yaml`, which needs a Proxmox hypervisor.

## What Chainsaw buys over the BATS suite

- **Readable tests** — a list of resources and expected states, not shell control flow. The `timeout N sh -ec "until kubectl get ..."` + `kubectl wait` pair that appeared ~100 times collapses into a single `assert` that polls existence and state together.
- **Distinguishable failure modes** — "object never created", "created but never ready", and "wrong status" all surface as a structured diff instead of an opaque shell timeout.
- **Automatic diagnostics** — `catch` blocks dump events, `describe`, and pod logs on any failure (the BATS suite only did this in `harbor.bats`, by hand).
- **Automatic cleanup** — resources Chainsaw applied are deleted (and waited on) in reverse order; `finally` covers operator-created leftovers.
- **CI-ready output** — a JUnit `chainsaw-report.xml` is emitted for the test summary.

## Test anatomy

Each suite is a directory with one or more `Test` docs (in one of the layouts above, usually a `chainsaw-test.yaml`) plus the manifests it applies. A step has `try` (operations: `apply`, `assert`, `error`, `script`, `delete`, …), optional `catch` (diagnostics on failure), and optional `finally` (teardown regardless of outcome).

Declarative suites assert on `status.conditions` and concrete fields. Inherently imperative suites keep their logic in `script` steps:

- **openbao** — `bao operator init`/`unseal` via `kubectl exec`.
- **kuberture** — `jq` on Service annotations + external-dns split-horizon log assertions.
- **vminstance** — a server-side dry-run eviction of the VM's launcher pod, checked against the VMI's `LiveMigratable` condition.
- **gateway** — admission-rejection cases that need `kubectl --as` impersonation or error-message greps; the tenant apex is read from the namespace `namespace.cozystack.io/host` label at runtime so they pass on any host.
- **kubernetes-latest/previous** — wrap `_lib/run-kubernetes.sh` (Kamaji bringup, port-forward, LB/NFS/ouroboros). The script `cd`s to the repo root (the test dir is `hack/e2e-chainsaw/<suite>`, so repo root is `../../..`).

## Conventions / gotchas (Chainsaw v0.2.15)

- Condition asserts use the **filter-as-list** form, not the documented `[0]` index:
  ```yaml
  status:
    (conditions[?type == 'Ready']):
    - status: "True"
  ```
  The `(conditions[?type == 'Ready'])[0]: {status: "True"}` idiom fails with "field not found in the input object".
- A reading of a failure diff: the **"actual" side is a projection onto the expected fields** — `status: {}` means the JMESPath expression failed, not that status is empty. Read the error line above the diff first.
- `error` with a bare resource ref (name only) asserts the resource **does not exist** (used for "PVC reclaimed", "no backup schedule", "child has no Gateway HR").
- `script` runs in the **test directory** with `$NAMESPACE` set to the config namespace (`tenant-test`).

## Initial WorkerClass upgrade scenario

The scenario runs in its own job, `E2E (worker upgrade)` in `pull-requests.yaml`, on a sandbox of its own; the `E2E (in-tree)` job keeps its fresh candidate install, its suites and its cap. `hack/worker-upgrade-needed.sh` selects the job for changes to what renders or runs the pools and to the lane's own inputs: the worker admission, class and restore code, the apps API types and the Application registry that turns a pool's spec into its release values, the parent and pool charts with their ApplicationDefinitions and platform sources, the `cozy-lib` library those charts render through, the worker-classes package, the bootstrap and KubeVirt providers, the lane's runner, suite, image-cache and workflow inputs. The leak, remediation and kube-context libraries the runner and the suite library source do not select it: a change under `hack/e2e-chainsaw/_lib/` already sends the in-tree job through its full suite list (`hack/select-e2e.sh`), and each of the three has its own unit tests. The installer, the install step and `go.mod`/`go.sum` do not select it, since the in-tree job's fresh candidate install exercises them; the install step's baseline branch runs only here, so a change to that branch alone goes untested until a selected change runs the lane. The worker image package does not select it either, because neither pool boots from its catalog, and neither do the API's defaulting, preset and validation packages (`pkg/apis/apps/defaulting`, `presets`, `validation`) or `pkg/config`, which holds the API server's kind registrations and the HelmRelease settings it applies (intervals, timeouts, wait strategy), none of them a pool's values. The job does not run for a fork or a release promotion. `hack/worker-upgrade-inputs.sh` validates the immutable tag/source/operator/packages bundle in `hack/testdata/worker-upgrade-baseline.json` and prepares the baseline installer from that exact Git object. The baseline is the v1.8.0 release, pinned by digest: a nightly's packages pin component images in the CI registry, which prunes them, while a release's operator, packages artifact and component images are published on GHCR. A release is cut on its own branch, so it is not an ancestor of the candidate. Preparing it requires the bundle to name the release tag whose commit and installer pins it carries, a platform migration target not above the candidate's, and a record of every non-merge release commit that `git cherry` finds no equivalent of in the candidate, comparing diffs with whitespace and line numbers removed: release preparation, or the candidate commit that carries the same change, which must be in the candidate's history and not in the release's. `git cherry` compares no merge commit, so a release merge that changes more than its parents merge to, a conflict resolution included, is refused, and so is a merge of more than two parents, which git does not re-merge. The record covers the commits `git cherry` reports and is reviewed by hand; the check does not prove that a release commit `git cherry` matches differs from its match in no whitespace, which YAML reads, nor that a backport and its counterpart make the same change, nor that release preparation only re-pins images and writes the changelog. The lane switches to a release with WorkerClass as its baseline once one exists. Missing or floating inputs fail rather than fall back to a fresh install. The job's install step installs this baseline, then runs only the `kubernetes-latest` suite, with candidate OpenAPI checks after it. It runs the lane's copy of that suite, which the runner writes next to it (`cozy_worker_upgrade_lane_suite`): the operations described as `in-tree only:`, the guest etcd maintenance job and client probes, are left out, as is the `kubernetes-sc-fallback-default` Test; `E2E (in-tree)` runs them on a fresh install.

The suite creates one default and one custom classless Talos pool before upgrading, with one real worker and a scheduled workload per pool. `md0` stores no OS setting, so it imports from the chart's default factory even when the in-sandbox mirror is up; the custom pool stores the baseline chart's whole Talos block, an empty kernel module list and, when the mirror is up, the mirror's URL in place of the factory. The cluster runs the newest Kubernetes minor that the baseline and the candidate share. In this mode the default pool `md0` runs one worker instead of the usual two and does not scale beyond it, so the two tenant nodes the suite waits for come from the two pools. The cluster also skips the Monitoring Agents toggle, which checks the combined monitoring release the baseline predates; `E2E (in-tree)` runs it on a fresh install. It captures application/release/worker identities and hashes of consumed templates, upgrades the same installer while preserving user values, and waits for the candidate source digest and worker backend. The controller must then move both pools onto a class without replacing a worker: `md0` onto the one platform `talos-<hash>` class, and the custom pool onto a `legacy-<hash>` class that carries its Talos release, schematic and kernel modules, each with its minor and the `kubevirt` substrate pinned. A refusal the controller records on a pool's release fails the run at once, except `ValuesReferences`, which the controller also records for a transient error reading a `valuesFrom` reference and retries; that one fails the run only if it is still there at the migration ceiling. Machine, VM and VMI identities and specs, the MachineDeployment specs, the MachineSets' names, UIDs, revisions and specs, the names, UIDs and specs of the bootstrap and infrastructure templates, the parent's values, the Nodes and the workloads must match the capture taken before the upgrade, 30 seconds later, and again at the end of the default-class step, minutes past the controllers' one-minute requeue; the pools' own values change by design and are not compared. The MachineDeployment and MachineSet specs are compared without their template labels and annotations, which Cluster API copies to the MachineSets and Machines in place without replacing a worker; the keys that changed since the capture before the upgrade go into `template-metadata-changed.txt` in each sample's observations. Their generations move with any spec change and are not compared: a rollout shows as a MachineSet of the next revision. When the Talos chart defaults differ between the baseline and the candidate, `md0`, which stores none, follows them as a pool without settings of its own did before WorkerClass: it still has to land on the platform class, its templates have to render the candidate's release and schematic, and its first capture after it replaced its worker becomes its reference, so a second roll still fails. The lane report then carries `chart defaults changed between baseline and candidate: <keys>` in `talos-defaults-moved.txt`. The custom pool is held to no roll either way. A pool created after the upgrade without a class must get the platform class, join, report the provider/tenant identity and run a scheduler-placed pod. Only this new pool is scaled to zero, and its Machine, VM, VMI, launcher and captured PVCs must drain. Platform values are not selector inputs: admission applies the default worker class only when a pool is created, so a change to it affects new pools only, which the admission tests cover. The custom pool's original worker remains untouched until final cleanup, and so does `md0`'s unless the chart defaults moved; peak guest count stays at three. Worker specs and opaque application/release values are hashed rather than exported. Schema-injected Application GET defaults are retained as separate wire observations, not confused with changed stored Helm values. The app ArtifactGenerators must have consumed the candidate package source, with their inventories matching the generated chart artifacts. The parent and both pool releases must reconcile their current chart artifacts and observed generations without reverting below the baseline Helm revision. An unchanged chart can remain at its deployed revision; stale Ready conditions are insufficient. Evidence is retained under `snapshots/worker-upgrade` in the normal report archive, the classes the pools landed on in `migration.json`. Cleanup runs once after the scenario; the creator and environment preparation are not repeated across the measurement boundary. Every Deployment, StatefulSet and DaemonSet the upgrade creates in a `cozy-*` namespace is recorded by its actual UID as an installation ancestor for the leak guard, since the pinned baseline lacks whatever main has added since; the worker controller must be among them unless the baseline already ran it. This exempts no namespace as such, no labels and no tenant workload: a workload a suite creates later, or in a tenant namespace, is still checked.

After the platform converges on the candidate, a failed or uninstalled Helm action the upgrade caused on any HelmRelease in the management cluster that is not suspended, tenant releases included, fails the run when that release retries in place (`RetryOnFailure`) and is reported otherwise; actions recorded before the upgrade belong to the baseline and are not judged. The job cap, 285 minutes, is the sum of what the job runs, listed in a comment beside it: the measured time before the suite, the lane's copy of the suite at its Chainsaw ceilings, the leak check and the 35-minute report reserve; a test holds it against the reserve the suite's preflight asks for. Required mode derives its deadline from the actual Actions job start, reserving 35 minutes for reporting and teardown, starts a suite only while time is left before that deadline, stops a suite still running when it arrives, and reports budget exhaustion as a failure, including unrun suites in the merged report. Its operation ceilings are not a claim that every full-suite failure path fits; a path that does not fit ends as a budget failure instead of overrunning the reporting reserve. The `E2E (in-tree)` job does not establish upgrade coverage. Changes limited to the shared leak/remediation guard, leak allowlist, generic shell test runner or OpenAPI checks do not select this worker-specific scenario. Source/unit results are not evidence that the real upgrade has executed successfully. The upgrade helper uses GNU coreutils; on macOS its unit fixtures require the installed GNU `gnubin` directory ahead of the system tools.

## Running locally

Requires a cluster with Cozystack installed and a `tenant-test` namespace (the environment `hack/e2e-install-cozystack.bats` produces). `bucket` and `seaweedfs` additionally need `mc`, `nc`, and `jq` on the host; `kuberture`/`openbao`/`foundationdb`/`securitygroup`/`computeplane`/`kubernetes-latest`/`kubernetes-previous`/`vminstance` need `jq`; `observability-proxy` needs `curl` and `nc`.

```bash
# install chainsaw
go install github.com/kyverno/chainsaw@latest   # or: brew install kyverno/chainsaw/chainsaw

# run all suites (config picked up from .chainsaw.yaml)
cd hack/e2e-chainsaw
chainsaw test

# run a single suite
chainsaw test postgres/
```

`kubernetes-latest`/`kubernetes-previous` each bring up a full tenant Kubernetes cluster (~25 min, real worker nodes) and `vminstance` boots a nested VM — expect a long run for the full set.

## CI integration

The `e2e` job in `.github/workflows/pull-requests.yaml` runs `make -C packages/core/testing test-chainsaw` (which execs `hack/e2e-chainsaw-run.sh` inside the e2e sandbox) and uploads `chainsaw-report.xml`. The runner calls `chainsaw test` once per suite directory, fails a suite whose pods outlive its cleanup by more than the default `timeouts.cleanup` (`LEAKED-PODS suite=<dir>` in the log; see `docs/agents/e2e-testing.md` §8 and `_lib/leak-allowlist.txt` for known, filed leaks), and merges the per-suite reports into that one file. A local `chainsaw test` as shown above runs the same tests without the leak check. The sandbox image (`packages/core/testing/images/e2e-sandbox/Dockerfile`) ships the `chainsaw` binary alongside `kubectl`/`helm`/`mc`/`jq`/`nc`, built from source with a patch that keeps an assert polling through transient API errors such as an etcd leader change; a released `chainsaw` run locally fails the assert on the first such error instead.
