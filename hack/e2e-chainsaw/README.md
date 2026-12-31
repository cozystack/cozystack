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

Suites: `postgres`, `bucket`, `mariadb`, `mongodb`, `redis`, `valkey`, `qdrant`, `clickhouse`, `kafka`, `kafka-metadata`, `rabbitmq`, `etcd`, `openbao`, `harbor`, `foundationdb`, `external-dns`, `kuberture`, `vminstance`, `gateway`, `opensearch`, `monitoring`, `kubernetes-latest`, `kubernetes-previous`, `securitygroup`, `seaweedfs`, `rustfs`, `computeplane`, `observability-proxy`, `gpuclass`. `kubernetes-proxmox` is parked as `chainsaw-test.yaml.disabled` and runs only in `.github/workflows/e2e-proxmox.yaml`, which needs a Proxmox hypervisor.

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
- **kubernetes-latest/previous** — wrap `_lib/run-kubernetes.sh` (Kamaji bringup, port-forward, LB/NFS/ouroboros); kubernetes-latest also adds a Kairos worker pool on a class it publishes, through `_lib/run-kubernetes-kairos.sh`. The script `cd`s to the repo root (the test dir is `hack/e2e-chainsaw/<suite>`, so repo root is `../../..`).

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

`E2E (worker upgrade, …)` checks the WorkerClass migration of running classless pools: it installs the release pinned in `hack/testdata/worker-upgrade-baseline.json`, brings up a tenant cluster with classless pools on it and upgrades the platform to this candidate, then, in the run `cozy_worker_upgrade_rolls_back` names, rolls the cluster back below WorkerClass with `cmd/workerclass-restore`.

The stages and what each requires are in `hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh`, from `cozy_worker_upgrade_apply` and `cozy_worker_upgrade_rollback`; the job is `e2e-worker-upgrade` in `.github/workflows/pull-requests.yaml`, with its cap in the comment beside `timeout-minutes`; `plan` selects it in its step `p` (`hack/worker-upgrade-needed.sh`); `hack/worker-upgrade-inputs.sh` guards the baseline (`prepare`) and writes each run's candidate (`defaults`).

It also goes red on what is not a WorkerClass defect: a candidate with another KubeVirt version than the baseline, because KubeVirt replaces a worker that cannot live-migrate when its own version changes (`workloadUpdateStrategy` in `packages/system/kubevirt/templates/kubevirt-cr.yaml`); and in the rollback, a component that cannot go back to the baseline, or a platform package the baseline has no chart for whose releases `cozy_worker_upgrade_rollback` does not leave out.

It runs in CI, for a pull request the `plan` job selects. `make bats-unit-tests` runs its unit tests; on macOS the upgrade library needs the GNU `gnubin` directory ahead of the system tools.

## Running locally

Requires a cluster with Cozystack installed and a `tenant-test` namespace (the environment `hack/e2e-install-cozystack.bats` produces). `bucket`, `seaweedfs` and `rustfs` additionally need `mc`, `nc`, and `jq` on the host (`rustfs` also `curl`); `kuberture`/`openbao`/`foundationdb`/`securitygroup`/`computeplane`/`kubernetes-latest`/`kubernetes-previous`/`vminstance` need `jq`; `observability-proxy` needs `curl` and `nc`.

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

The `e2e` job in `.github/workflows/pull-requests.yaml` runs `make -C packages/core/testing test-chainsaw` (which execs `hack/e2e-chainsaw-run.sh` inside the e2e sandbox) and uploads `chainsaw-report.xml`. The runner calls `chainsaw test` once per suite directory, fails a suite whose pods, or the Secrets cert-manager wrote for it, outlive its cleanup by more than the default `timeouts.cleanup` (`LEAKED-PODS suite=<dir>` or `LEAKED-SECRETS suite=<dir>` in the log; see `docs/agents/e2e-testing.md` §8 and `_lib/leak-allowlist.txt` for known, filed leaks), and merges the per-suite reports into that one file. A local `chainsaw test` as shown above runs the same tests without the leak check. The sandbox image (`packages/core/testing/images/e2e-sandbox/Dockerfile`) ships the `chainsaw` binary alongside `kubectl`/`helm`/`mc`/`jq`/`nc`, built from source with a patch that keeps an assert polling through transient API errors such as an etcd leader change; a released `chainsaw` run locally fails the assert on the first such error instead.

The `gpuclass` suite advertises a fake extended resource on a node compatible with its already populated disk. It checks class status, declared VM and worker-pool budgets, vGPU entitlement refusal, VMI GPU entries, launcher tolerations and scheduling, and GPU units in the launcher pod's existing `Workload`. Three later steps rename the backend resource of a running class, delete and recreate the class, and forge a pod annotation: the running class keeps its usage under the rename, the VMI keeps the class UID it was admitted under after the recreation, and the forged pod falls back to raw resource usage. CI has no GPU device plugin: the suite does not prove device allocation, VMI sync, guest boot or guest drivers. A launcher with no device plugin behind the fake resource exits after KubeVirt's `--qemu-timeout` (240s plus jitter, counted from launcher start), and the explicit step timeouts from `launcher-schedules-with-class-tolerations` to `recreated-class-does-not-rewrite-the-admitted-uid` sum to less, so a new step in that range has to fit the same budget.

On a reused local cluster, a `gpuclass` run killed before its cleanup can leave the `gpu` Tenant with its VM and the fake GPU capacity on a node, and the next run fails on what is left. Before running it again, delete the `gpu` Tenant in `tenant-test` and wait until the `tenant-test-gpu` namespace is gone, then clear the node with the suite's own cleanup commands: `kubectl patch node <node> --subresource=status --type=json --patch '[{"op":"remove","path":"/status/capacity/nvidia.com~1E2E_FAKE_GPU"}]'` and `kubectl label node <node> e2e.cozystack.io/fake-gpu-`.
