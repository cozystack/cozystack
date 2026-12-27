#!/usr/bin/env bats

@test "Deploy cilium-leak-healer watchdog (best-effort)" {
  # Interim mitigation for the Cilium in-memory endpoint leak (cilium/cilium#38313
  # class): a deleted pod's endpoint is orphaned in the agent's registry, IPAM
  # re-hands its IP to a new pod, and the agent then rejects the new sandbox with
  # "IP <X> is already in use" until an agent restart. The watchdog runs as an
  # in-cluster Job that first surgically evicts only the orphaned endpoint and,
  # if the leaked IP keeps recurring (the leak is in agent in-memory state that
  # endpoint-disconnect/delete-reschedule cannot reach), escalates to restarting
  # that node's cilium-agent — bounded by a per-node cap. It covers install and
  # (the Job outlives this file) the whole app suite.
  #
  # This is a real @test, NOT a bats setup_file hook: the e2e runner
  # (hack/cozytest.sh) only executes @test functions — it never invokes
  # setup_file/teardown_file — so a hook would silently never run. It is placed
  # first so the watchdog is up before the install churn. Best-effort: the leak's
  # primary trigger (VPA Auto eviction) is removed separately by the
  # monitoring/etcd VPA->Initial fixes, so this is only the reactive net for
  # residual churn and must never fail the suite. The heal logic stays in
  # hack/e2e-cilium-endpoint-leak-healer.sh (single source of truth), shipped to
  # the pod via a ConfigMap built here. Remove this test, that script, and
  # hack/e2e-cilium-leak-healer.yaml once a fixed Cilium ships.
  kubectl create configmap cilium-leak-healer -n kube-system \
    --from-file=heal.sh=hack/e2e-cilium-endpoint-leak-healer.sh \
    --dry-run=client -o yaml | kubectl apply -f - || true
  kubectl apply -f hack/e2e-cilium-leak-healer.yaml || true
  # Confirm it landed (visible in the cozytest.sh trace); never fail on a band-aid.
  if kubectl -n kube-system get job cilium-leak-healer >/dev/null 2>&1; then
    echo "cilium-leak-healer Job created"
  else
    echo "WARNING: cilium-leak-healer Job NOT created — watchdog inactive this run"
  fi
}

@test "Deploy Talos image factory cache (best-effort e2e mirror)" {
  # Tenant Kubernetes worker VMs boot from a Talos raw disk image that CDI
  # streams over HTTP from the public Talos Image Factory. That endpoint has no
  # byte-range support and intermittently stream-resets/stalls mid-transfer from
  # the CI runner, so a worker DataVolume import can hang past the chart's
  # 12-minute node-join deadline and fail (or merely make) the kubernetes-* tests
  # (see cozystack/cozystack#3231). This Deployment fetches the image ONCE with a
  # hard curl retry loop and serves it locally; tenant pools then name a
  # WorkerClass whose imageFactoryURL is its Service. Deployed here (before the long
  # install) so the seed download overlaps the install churn — readiness is gated
  # at point-of-use in hack/e2e-chainsaw/_lib/talos-image-cache.sh, called from
  # run-kubernetes.sh, which falls back to the public factory if the mirror never
  # becomes Available, so this can only help.
  # Best-effort: never fail the suite on the band-aid. Remove once tenant workers
  # no longer bulk-pull the OS image from the public internet in CI.
  local seeds
  . hack/e2e-chainsaw/_lib/talos-image-cache.sh
  seeds=$(talos_image_cache_seeds) || {
    echo "WARNING: could not read talos.schematicID/version from packages/system/kubernetes-worker-classes/files/worker-defaults.json — skipping mirror (fallback to public factory)"
    return 0
  }
  # The CiliumClusterwideNetworkPolicy in the manifest is intentionally NOT applied
  # here: Cilium's CRDs do not exist until Cozystack is installed (below), so
  # applying it now would error. It is applied at point-of-use by
  # hack/e2e-chainsaw/_lib/talos-image-cache.sh once Cilium is up.
  sed -e "s|__SEEDS__|${seeds}|g" hack/e2e-talos-image-cache.yaml \
    | yq 'select(.kind != "CiliumClusterwideNetworkPolicy")' \
    | kubectl apply -f - || echo "WARNING: failed to apply talos-image-cache (fallback to public factory)"
  if kubectl -n kube-system get deploy talos-image-cache >/dev/null 2>&1; then
    echo "talos-image-cache Deployment created (seeding ${seeds} in background)"
  else
    echo "WARNING: talos-image-cache Deployment NOT created — tenant workers will use public factory.talos.dev"
  fi
}

@test "Required installer chart exists" {
  if [ ! -f packages/core/installer/Chart.yaml ]; then
    echo "Missing: packages/core/installer/Chart.yaml" >&2
    exit 1
  fi
}

@test "Pre-pull platform images" {
  # Cluster-member workloads (OVN raft, LINSTOR) fail if replicas start at
  # different times due to image-pull stagger across nodes. Pre-pull these
  # images to every node so all replicas start with images already cached.
  #
  # Source images directly from the rendered charts so version bumps stay in
  # sync automatically. yq walks every PodSpec-shaped object and emits the
  # images of each container — this scopes the result to images the kubelet
  # actually pulls (skips configmap fields and CRD examples that happen to
  # contain an `image:` key). Add a chart here when a new peer-sensitive
  # workload is found.
  #
  # `select(. != null)` drops container entries that carry no image. The pod
  # templates embedded in a LinstorCluster CR are strategic-merge fragments,
  # so one that overrides only `args` has no image of its own to pull.
  # Without the filter yq emits a bare `null`, which reaches the prepull
  # DaemonSet as a container with an empty image and fails apply with a
  # message naming a container index rather than the chart behind it.
  # Stage each render AND the yq filter through tmp files instead of
  # piping. Two constraints stack here: `set -x` would expand any
  # `var=$(helm ...)` capture into the trace and balloon CI logs, and
  # `set -o pipefail` is unavailable because hack/cozytest.sh runs under
  # /bin/sh which is dash on Ubuntu CI. Redirection keeps each step as a
  # standalone command — set -e catches a failure at any stage (helm
  # render, yq filter, prepull) without needing pipefail and without
  # leaking rendered YAML into the trace.
  local kubeovn_yaml linstor_yaml certmanager_yaml images_list
  kubeovn_yaml=$(mktemp)
  linstor_yaml=$(mktemp)
  certmanager_yaml=$(mktemp)
  images_list=$(mktemp)
  helm template packages/system/kubeovn > "$kubeovn_yaml"
  helm template packages/system/linstor > "$linstor_yaml"
  helm template packages/system/cert-manager > "$certmanager_yaml"
  yq -N '
      (..|select(has("containers"))|.containers[]|.image|select(. != null)),
      (..|select(has("initContainers"))|.initContainers[]|.image|select(. != null))
    ' "$kubeovn_yaml" "$linstor_yaml" "$certmanager_yaml" > "$images_list"
  # The failure-only Talos diagnostics Pod can land on any node. The sandbox's
  # upstream talosctl binary is static, so cache its pinned Alpine base on every
  # node while the cluster is healthy instead of cold-pulling on a failure path.
  printf '%s\n' 'docker.io/alpine/k8s:1.36.2@sha256:44ef4942e171939b9c665a4a84beb80e2dcdb9a24330d4651cfdfd2e9deecc47' \
    >> "$images_list"
  hack/e2e-prepull-images.sh < "$images_list"
  rm -f "$kubeovn_yaml" "$linstor_yaml" "$certmanager_yaml" "$images_list"
}

@test "Install Cozystack" {
  # Install cozy-installer chart (operator installs CRDs on startup via --install-crds)
  local installer_chart=packages/core/installer
  # Only the baseline install passes values: on a fresh install the chart's own
  # defaults stay defaults instead of showing up as user values.
  local installer_values=
  if [ "${COZY_WORKER_UPGRADE_MODE:-off}" = required ]; then
    installer_chart=_out/worker-upgrade-baseline/packages/core/installer
    [ -f "$installer_chart/Chart.yaml" ] || { echo "required upgrade baseline chart is missing" >&2; return 1; }
    bash hack/worker-upgrade-inputs.sh values _out/worker-upgrade-baseline/bundle.json > _out/worker-upgrade-baseline/install-values.json
    installer_values=_out/worker-upgrade-baseline/install-values.json
  fi
  helm upgrade installer "$installer_chart" \
    --install \
    --namespace cozy-system \
    --create-namespace \
    ${installer_values:+--values "$installer_values"} \
    --set cozystackOperator.helmReleaseInterval=30s \
    --timeout 2m

  # The pre-install hook (cozy-system-labeler) must have stamped the PSA and
  # cozystack identity labels onto cozy-system. Operator pods need
  # enforce=privileged for hostNetwork=true; a silent regression in the hook
  # would let helm install succeed but break operator admission downstream.
  kubectl get ns cozy-system -o jsonpath='{.metadata.labels.pod-security\.kubernetes\.io/enforce}' | grep -qx privileged
  kubectl get ns cozy-system -o jsonpath='{.metadata.labels.cozystack\.io/system}' | grep -qx true

  # Wait for the ROLLOUT, not for condition=Available: once maxUnavailable
  # reaches replicas the minimum available replica count is 0, so Available
  # reports True with no pod running and a broken operator image passes in
  # milliseconds, surfacing minutes later as a CRD timeout that blames the wrong
  # component. `rollout status` reads updated and available replicas directly,
  # and stays correct whatever strategy the chart carries.
  #
  # It still only proves a container started, not that the operator is healthy:
  # there is no readiness probe, so one that starts and then dies mid-install
  # passes here and is caught by the CRD waits below instead.
  #
  # This is the only readiness gate for the operator, since the helm step above
  # drops --wait, so the timeout must cover scheduling and a cold pull of an
  # image that is not in the prepull set.
  kubectl rollout status deployment/cozystack-operator -n cozy-system --timeout=5m || {
    echo "=== deployment/cozystack-operator rollout did not complete ==="
    kubectl get deployment/cozystack-operator -n cozy-system -o yaml 2>&1 || true
    echo "=== cozy-system pods ==="
    kubectl get pods -n cozy-system -o wide 2>&1 || true
    # The two shapes this gate exists to catch need different evidence, and
    # neither is in `get pods -o wide`. ImagePullBackOff produces no logs at
    # all, and CrashLoopBackOff puts the stack trace in the container that
    # already died, so describe carries the first and --previous the second.
    echo "=== cozystack-operator pod detail ==="
    kubectl describe pod -n cozy-system -l app=cozystack-operator 2>&1 || true
    echo "=== cozystack-operator logs ==="
    kubectl logs -n cozy-system -l app=cozystack-operator --all-containers --tail=50 2>&1 || true
    echo "=== cozystack-operator logs, previous container ==="
    kubectl logs -n cozy-system -l app=cozystack-operator --all-containers --previous --tail=50 2>&1 || true
    echo "=== cozy-system events ==="
    kubectl get events -n cozy-system --sort-by=.lastTimestamp 2>&1 | tail -30 || true
    false
  }

  # Wait for operator to install CRDs (happens at startup before reconcile loop).
  # kubectl wait fails immediately if the CRD does not exist yet, so poll until it appears first.
  timeout 120 sh -ec 'until kubectl wait crd/packages.cozystack.io --for=condition=Established --timeout=10s 2>/dev/null; do sleep 2; done'
  timeout 120 sh -ec 'until kubectl wait crd/packagesources.cozystack.io --for=condition=Established --timeout=10s 2>/dev/null; do sleep 2; done'

  # Wait for operator to create the platform PackageSource
  timeout 120 sh -ec 'until kubectl get packagesource cozystack.cozystack-platform >/dev/null 2>&1; do sleep 2; done'

  # The storage control plane this install deploys. Set once here and read by
  # both the generator, which passes it to the platform, and the prep, which
  # needs it to take the matching branch and will not guess.
  export COZY_STORAGE_BACKEND="${COZY_STORAGE_BACKEND:-linstor}"

  # Stage the generated manifest instead of piping it into kubectl: cozytest
  # runs under /bin/sh without pipefail, so a generator failure in a pipeline
  # could be hidden by kubectl successfully applying empty input.
  local platform_packages
  platform_packages=$(mktemp)
  hack/e2e-platform-packages.sh > "$platform_packages"
  kubectl apply -f "$platform_packages"
  rm -f "$platform_packages"

  # Launch storage + LB configuration in the background. It waits for its own
  # prerequisites while the platform controllers reconcile HelmReleases, so
  # the costs overlap even though the authoritative readiness gate starts only
  # after prep has finished.
  hack/e2e-post-install-prep.sh > /tmp/post-install-prep.log 2>&1 &
  POST_PREP_PID=$!

  echo "Waiting for post-install-prep to complete"
  if ! wait "$POST_PREP_PID"; then
    cat /tmp/post-install-prep.log >&2
    echo "post-install-prep failed" >&2
    exit 1
  fi
  cat /tmp/post-install-prep.log

  # One authoritative gate, on fresh lists. A bare `kubectl wait --all` takes
  # one snapshot and can miss releases created a moment later; it also waits
  # the full timeout after Flux has already declared Stalled=True. The helper
  # re-lists, requires the all-Ready name set to stay stable for 5s, and fails
  # immediately on Stalled. The 11-release floor preserves the old >10
  # existence backstop without the masked pacing wait.
  . hack/e2e-wait-helmreleases.sh
  cozy_wait_all_helmreleases_ready 900 11 5 2
}

@test "Wait for Cluster‑API provider deployments" {
  # Wait for Cluster‑API provider deployments
  timeout 120 sh -ec 'until kubectl get deploy -n cozy-cluster-api capi-controller-manager capi-kamaji-controller-manager capi-kubeadm-bootstrap-controller-manager capi-operator-cluster-api-operator capk-controller-manager >/dev/null 2>&1; do sleep 1; done'
  kubectl wait deployment/capi-controller-manager deployment/capi-kamaji-controller-manager deployment/capi-kubeadm-bootstrap-controller-manager deployment/capi-operator-cluster-api-operator deployment/capk-controller-manager -n cozy-cluster-api --timeout=2m --for=condition=available
}

@test "Check Cozystack API service" {
  timeout 60 sh -ec 'until kubectl get apiservices/v1alpha1.apps.cozystack.io apiservices/v1alpha1.core.cozystack.io >/dev/null 2>&1; do sleep 2; done'
  kubectl wait --for=condition=Available apiservices/v1alpha1.apps.cozystack.io apiservices/v1alpha1.core.cozystack.io --timeout=2m
}

@test "Configure Tenant and wait for applications" {
  # Patch root tenant and wait for its releases

  # cozystack-api can report its APIService Available while a freshly-rolled pod
  # has not yet loaded the requestheader client-CA — it then drops the
  # front-proxy identity and answers as system:anonymous (403). The Available
  # wait in the previous test does not cover that. Prove an AUTHENTICATED
  # request against the actual resource succeeds before the patch's own GET.
  timeout 120 sh -ec 'until kubectl get tenants.apps.cozystack.io root -n tenant-root >/dev/null 2>&1; do sleep 2; done'
  local storage_class
  storage_class="${COZY_E2E_STORAGE_CLASS:-replicated}"
  case "$storage_class" in
    replicated) ;;
    local)
      # The Tenant patch below leaves root monitoring off, so VictoriaLogs does
      # not render in this run; the override is here for a run that turns it
      # on. VictoriaLogs is the only root-tenant workload that explicitly
      # defaults to replicated instead of inheriting the cluster's default
      # StorageClass, and the container lane has no DRBD and intentionally
      # exposes only local. The override goes into the values Secret before the
      # Tenant patch, so the monitoring HelmRelease's first render creates local
      # claims. Patching that HelmRelease after creation races the operator: a
      # replicated PVC can be created first, and storageClassName is immutable.
      # Flux drift detection is disabled, so the owning cozystack-basics release
      # does not rewrite this E2E-only live override on its ordinary interval.
      local root_values_b64_file root_values_file root_values_patch_file
      root_values_b64_file=$(mktemp)
      root_values_file=$(mktemp)
      root_values_patch_file=$(mktemp)
      kubectl get secret cozystack-values -n tenant-root -o jsonpath='{.data.values\.yaml}' > "$root_values_b64_file"
      base64 -d "$root_values_b64_file" > "$root_values_file"
      COZY_E2E_STORAGE_CLASS="$storage_class" yq -i \
        '.logsStorages = [{"name":"generic","retentionPeriod":"1","storage":"10Gi","storageClassName":strenv(COZY_E2E_STORAGE_CLASS)}]' \
        "$root_values_file"
      jq -Rs '{"stringData":{"values.yaml":.}}' < "$root_values_file" > "$root_values_patch_file"
      kubectl patch secret cozystack-values -n tenant-root --type merge --patch-file "$root_values_patch_file"
      rm -f "$root_values_b64_file" "$root_values_file" "$root_values_patch_file"
      ;;
    *)
      echo "COZY_E2E_STORAGE_CLASS must be local or replicated, got '$storage_class'" >&2
      return 1
      ;;
  esac

  # Root monitoring stays off: no suite inspects the tenant-root instance, and
  # its bring-up (VictoriaMetrics, VictoriaLogs, Grafana and its CNPG database)
  # competes with the rest of the install for node capacity, so a slow start
  # could fail a pull request that never touched monitoring. The monitoring
  # package itself stays installed, because tenant-application declares
  # dependsOn cozystack.monitoring-application. Turning it on also means
  # flipping monitoring.rootEnabled in hack/e2e-platform-packages.sh.
  #
  # The root etcd stays off as well: every tenant Kubernetes cluster brings its
  # own, and leaving the shared one off is what proves a cluster comes up with
  # no tenant etcd anywhere above it.
  kubectl patch tenants/root --namespace tenant-root --type merge --patch '{"spec":{"host":"example.org","ingress":true,"monitoring":false,"etcd":false,"isolated":true, "seaweedfs": true}}'

  timeout 60 sh -ec 'until kubectl get hr --namespace tenant-root ingress seaweedfs tenant-root >/dev/null 2>&1; do sleep 1; done'
  # tenant-root parent HR only flips Ready after every child HR is Ready,
  # so listing the children this patch enables plus the parent gives precise
  # failure messages without redundant separate waits. seaweedfs now
  # installs as a serial chain seaweedfs-db (CNPG bootstrap) ->
  # seaweedfs-system (master raft quorum) -> seaweedfs wrapper, which
  # pushes the parent's Ready flip to ~5-6 min on an idle runner. On a loaded
  # runner the tenant stack only starts creating pods ~9-10 min in, so the
  # parent's Ready can land past the HR's single 15m timeout window; the HR
  # re-reconciles every 1m until it converges, so this wait is 20m to observe
  # that eventual Ready rather than expiring first.
  kubectl wait hr/ingress hr/seaweedfs hr/tenant-root \
    -n tenant-root --timeout=20m --for=condition=ready


  # Expose Cozystack services through ingress
  kubectl patch package cozystack.cozystack-platform --type merge -p '{"spec":{"components":{"platform":{"values":{"publishing":{"exposedServices":["api","dashboard","cdi-uploadproxy","vm-exportproxy","keycloak"]}}}}}}'

  # NGINX ingress controller
  timeout 60 sh -ec 'until kubectl get deploy root-ingress-controller -n tenant-root >/dev/null 2>&1; do sleep 1; done'
  kubectl wait deploy/root-ingress-controller -n tenant-root --timeout=10m --for=condition=available
}

@test "Keycloak OIDC stack is healthy" {
  # Only oidc.enabled is set here: keycloakInternalUrl defaults to the in-cluster
  # keycloak Service, which makes oauth2-proxy skip OIDC discovery and route the
  # backend calls (token/jwks/userinfo/logout) through that Service.
  kubectl patch package cozystack.cozystack-platform --type merge -p '{"spec":{"components":{"platform":{"values":{"authentication":{"oidc":{"enabled":true}}}}}}}'

  timeout 120 sh -ec 'until kubectl get hr -n cozy-keycloak keycloak keycloak-configure keycloak-operator >/dev/null 2>&1; do sleep 1; done'
  kubectl wait hr/keycloak hr/keycloak-configure hr/keycloak-operator -n cozy-keycloak --timeout=20m --for=condition=ready

  # Enabling OIDC swaps the dashboard's token-proxy container for oauth2-proxy,
  # so the dashboard is the consumer that proves the internal-URL default works.
  # The install-time all-HelmRelease gate ran before this test flipped the flag
  # and only ever saw the token-proxy shape, so nothing has re-checked the
  # dashboard on the OIDC path.
  #
  # Waiting on hr/dashboard directly would be vacuous: it is still Ready=True
  # from the token-proxy install, so `--for=condition=ready` returns instantly
  # against the stale condition, before Flux has even consumed the patched
  # values. Gate on an observable that exists ONLY on the OIDC path instead --
  # the auth-proxy container appearing in the gatekeeper Deployment -- which is
  # reached only after the new values are rendered.
  timeout 600 sh -ec 'until kubectl get deploy/incloud-web-gatekeeper -n cozy-dashboard -o jsonpath="{.spec.template.spec.containers[*].name}" 2>/dev/null | grep -qw auth-proxy; do sleep 5; done' || {
    echo "=== gatekeeper never re-rendered with the auth-proxy container after enabling OIDC ==="
    echo "=== the patched values likely never reached the dashboard HelmRelease ==="
    kubectl get package cozystack.cozystack-platform -o yaml 2>&1 || true
    kubectl get hr/dashboard -n cozy-dashboard -o yaml 2>&1 || true
    kubectl get deploy/incloud-web-gatekeeper -n cozy-dashboard -o yaml 2>&1 || true
    false
  }

  # Then wait for the ROLLOUT, not for condition=available. The Deployment has
  # replicas: 1 and maxUnavailable: 25%, which rounds down to 0, so Kubernetes
  # keeps the old token-proxy pod up while the new one starts: Available stays
  # True on the strength of the OLD ReplicaSet even as the new auth-proxy pod
  # crashloops. `rollout status` is the check that only succeeds once the
  # UPDATED pod is available.
  #
  # That is what gives this case teeth: were the default to regress to the
  # external hostname, oauth2-proxy would do OIDC discovery against
  # keycloak.example.org -- the e2e host placeholder does not resolve -- and
  # crashloop, failing the rollout instead of shipping the regression.
  kubectl rollout status deploy/incloud-web-gatekeeper -n cozy-dashboard --timeout=10m || {
    echo "=== deploy/incloud-web-gatekeeper rollout did not complete after enabling OIDC ==="
    kubectl get deploy/incloud-web-gatekeeper -n cozy-dashboard -o yaml 2>&1 || true
    echo "=== cozy-dashboard pods ==="
    kubectl get pods -n cozy-dashboard -o wide 2>&1 || true
    echo "=== auth-proxy logs ==="
    kubectl logs -n cozy-dashboard -l app.kubernetes.io/name=gatekeeper --all-containers --tail=50 2>&1 || true
    false
  }

  # Not the vacuous wait described above: past the rollout gate the HelmRelease
  # has necessarily been re-reconciled, so Ready here means the whole upgrade
  # converged -- not just the one Deployment this test watched.
  kubectl wait hr/dashboard -n cozy-dashboard --timeout=10m --for=condition=ready

  # The login redirect oauth2-proxy builds from the alpha config: the realm path
  # must reach the browser-facing auth URL, an allowed kc_idp_hint must be passed
  # through to Keycloak, and a value outside the allow pattern must be dropped.
  # Asserted after the port-forward is gone: on failure set -e would skip a kill
  # placed after the assertion, and a trap would hide the TAP line.
  pf_log=$(mktemp)
  kubectl -n cozy-dashboard port-forward deploy/incloud-web-gatekeeper 18000:8000 >"$pf_log" 2>&1 &
  pf_pid=$!
  hinted=""
  rejected=""
  if timeout 30 sh -ec 'until nc -z localhost 18000; do sleep 0.2; done'; then
    hinted=$(curl -sS -o /dev/null -w '%{redirect_url}' 'http://localhost:18000/oauth2/start?kc_idp_hint=e2e-idp') || true
    rejected=$(curl -sS -o /dev/null -w '%{redirect_url}' 'http://localhost:18000/oauth2/start?kc_idp_hint=e2e%26prompt%3Dnone') || true
  fi
  kill "$pf_pid" 2>/dev/null || true
  wait "$pf_pid" 2>/dev/null || true

  case "$hinted" in
    https://keycloak.example.org/realms/cozy/protocol/openid-connect/auth\?*\&kc_idp_hint=e2e-idp\&*|https://keycloak.example.org/realms/cozy/protocol/openid-connect/auth\?*\&kc_idp_hint=e2e-idp) ;;
    *)
      echo "=== /oauth2/start?kc_idp_hint=e2e-idp did not redirect to the cozy realm with the hint ==="
      echo "Location: ${hinted:-<none>}"
      cat "$pf_log"
      false
      ;;
  esac
  case "$rejected" in
    https://keycloak.example.org/realms/cozy/protocol/openid-connect/auth\?*kc_idp_hint*|https://keycloak.example.org/realms/cozy/protocol/openid-connect/auth\?*prompt=none*)
      echo "=== a kc_idp_hint outside the allow pattern reached the Keycloak URL ==="
      echo "Location: $rejected"
      false
      ;;
    https://keycloak.example.org/realms/cozy/protocol/openid-connect/auth\?*) ;;
    *)
      echo "=== /oauth2/start with a rejected kc_idp_hint did not redirect to Keycloak ==="
      echo "Location: ${rejected:-<none>}"
      cat "$pf_log"
      false
      ;;
  esac
  rm -f "$pf_log"
}

@test "Aggregated API rejects Tenant name with dashes" {
  # Regression guard: the tenant Helm chart's tenant.name helper splits the
  # Release.Name on "-" and fails unless the result is exactly
  # ["tenant", "<name>"]. The aggregated API must catch tenant names
  # containing dashes up-front with a tenant-specific error, instead of
  # silently accepting the Application and letting Flux fail later.

  # Defensive cleanup: if a prior regression left foo-bar in the cluster,
  # remove it before exercising the validation so we are not observing
  # stale state. Safe even in the happy path because of --ignore-not-found.
  kubectl delete tenants.apps.cozystack.io foo-bar -n tenant-root --ignore-not-found

  # Preflight: tenant-root is created by earlier tests in this suite. Fail
  # loudly if it is missing so this test does not silently trigger an
  # unrelated "namespace not found" error and misreport as a pass.
  kubectl get namespace tenant-root

  # --validate=ignore forces kubectl to skip client-side OpenAPI validation
  # and send the payload straight to the aggregated API. This guarantees the
  # server-side name check runs and the error we grep for is the tenant
  # contract error, not a kubectl schema rejection. (--validate=false is the
  # deprecated alias.)
  local output rc
  # Run the apply in its own subshell so we can capture BOTH stdout+stderr
  # AND the exit code explicitly, without `|| true` swallowing a real failure
  # mode (e.g. network error, auth failure) that should also fail the test.
  output=$(
    kubectl apply --validate=ignore -f - 2>&1 <<EOF
apiVersion: apps.cozystack.io/v1alpha1
kind: Tenant
metadata:
  name: foo-bar
  namespace: tenant-root
spec: {}
EOF
  ) && rc=0 || rc=$?
  echo "kubectl apply exit=$rc, output=$output"
  # kubectl MUST have failed: success would mean validation regressed.
  [ "$rc" -ne 0 ]
  # Assert the tenant-specific message is present (distinguishes from
  # generic DNS-1035 errors and from network/auth failures).
  echo "$output" | grep -q "tenant names must"
  # And assert kubectl did NOT report creation — if validation regressed
  # into a "warn" variant, the server could still accept the object. A bare
  # `! echo | grep` is vacuous under cozytest's `set -e` (suppressed for any
  # command whose status is inverted with `!`), so the regression would slip
  # through; assert via `if ...; false`.
  if echo "$output" | grep -qi "created"; then echo "FAIL: kubectl reported the tenant as created — validation must reject it, not warn"; false; fi

  # Post-condition cleanup: even though we expect validation to reject the
  # create, removing foo-bar unconditionally keeps the cluster clean for
  # subsequent tests in case validation regresses and the object is created.
  kubectl delete tenants.apps.cozystack.io foo-bar -n tenant-root --ignore-not-found
}

@test "Create tenant with isolated mode enabled" {
  kubectl -n tenant-root get tenants.apps.cozystack.io test ||
  kubectl apply -f - <<EOF
apiVersion: apps.cozystack.io/v1alpha1
kind: Tenant
metadata:
  name: test
  namespace: tenant-root
spec:
  etcd: false
  host: ""
  ingress: false
  isolated: true
  monitoring: false
  resourceQuotas:
    cpu: "60"
    memory: "128Gi"
    # 200Gi so back-to-back tenant Kubernetes tests
    # (kubernetes-latest, kubernetes-previous) don't run into
    # ResourceQuota during CDI's second-phase scratch PVC allocation.
    # Each tenant provisions 2 worker VMs × 20Gi disk + 21Gi CDI scratch
    # during import, and kubernetes-latest adds a 20Gi Kairos pool disk;
    # when kubernetes-latest teardown's DRBD detach lags past
    # cozy_wait_tenant_drained, the leftover 60Gi of latest's worker PVCs
    # stays counted against tenant-quota while kubernetes-previous is
    # already asking for its own 40Gi + ~21Gi scratch: the scratch PVC
    # create call trips a 100Gi ceiling and the second worker's
    # DataVolume stalls in ImportInProgress indefinitely.
    storage: "200Gi"
  seaweedfs: false
EOF
  timeout 60 sh -ec 'until kubectl get hr/tenant-test -n tenant-root >/dev/null 2>&1; do sleep 2; done'
  kubectl wait hr/tenant-test -n tenant-root --timeout=1m --for=condition=ready
  timeout 60 sh -ec 'until kubectl get namespace tenant-test >/dev/null 2>&1; do sleep 2; done'
  kubectl wait namespace tenant-test --timeout=20s --for=jsonpath='{.status.phase}'=Active
  # Wait for ResourceQuota to appear and assert values
  timeout 60 sh -ec 'until [ "$(kubectl get quota -n tenant-test --no-headers 2>/dev/null | wc -l)" -ge 1 ]; do sleep 1; done'
  kubectl get quota -n tenant-test \
    -o jsonpath='{range .items[*]}{.spec.hard.requests\.memory}{" "}{.spec.hard.requests\.storage}{"\n"}{end}' \
    | grep -qx '137438953472 200Gi'

  # Assert LimitRange defaults for containers
  kubectl get limitrange -n tenant-test \
  -o jsonpath='{range .items[*].spec.limits[*]}{.default.cpu}{" "}{.default.memory}{" "}{.defaultRequest.cpu}{" "}{.defaultRequest.memory}{"\n"}{end}' \
  | grep -qx '250m 128Mi 25m 128Mi'
}

@test "Tenant super-admin holds no write verb outside the allowlist" {
  # cozy:tenant:super-admin is aggregated from every ClusterRole labelled for
  # it or for a level below, across several packages, so a write path into a
  # tenant namespace can arrive without touching the role that names it. The
  # raw kubevirt.io VirtualMachine grant did: a '*' that let a tenant size a VM
  # outside any application. The effective rules are read back from the
  # apiserver, after aggregation, and any write verb the allowlist does not
  # name fails the test; adding a line there is the statement that the write
  # is accounted for.
  #
  # The bare system:authenticated identity is subtracted first, so what
  # Kubernetes grants every user (the selfsubject* reviews) does not tie the
  # list to a Kubernetes version. An allowlisted line the cluster does not
  # grant is reported without failing: a lane with COZY_DISABLED_PACKAGES set
  # lacks the tenant roles those packages ship.
  #
  # Rules and status come from the same SelfSubjectRulesReview response, so
  # a partial list cannot pass on the strength of a later, complete one.
  # can-i --list hides both failure modes behind exit 0: it only warns on
  # incomplete, and says nothing when RBAC reports an evaluationError with
  # incomplete left false. The jq rendering keeps can-i's resource column,
  # which the allowlist is written in.
  #
  # Lines covered by a wildcard grant are folded into it, so a '*' on a whole
  # group (apps.cozystack.io, the gated API) does not make every new kind an
  # allowlist edit. Staged through files rather than pipes: /bin/sh here has
  # no pipefail, and a failed kubectl must not pass as an empty grant list.
  local complete normalize subsume review allowlist granted baseline effective unexpected missing f
  complete='.status.incomplete == false and (.status.evaluationError // "") == ""'
  normalize='.status.resourceRules[] | . as $r
    | ($r.resourceNames // [] | if length == 0 then ["-"] else . end)[] as $name
    | $r.apiGroups[] as $group | $r.resources[] as $resource | $r.verbs[] as $verb
    | select($verb != "get" and $verb != "list" and $verb != "watch")
    | ($resource | split("/")) as $part
    | $part[0] + (if $group == "" then "" else "." + $group end)
      + (if ($part | length) > 1 then "/" + ($part[1:] | join("/")) else "" end)
      + " " + $name + " " + $verb'
  subsume='NR == FNR { have[$0] = 1; next }
    {
      dot = index($1, ".")
      if (dot > 1 && $1 !~ /^\*\./ && (("*" substr($1, dot) " - *") in have)) next
      if ($3 != "*" && (($1 " " $2 " *") in have)) next
      print
    }'
  review=$(mktemp); allowlist=$(mktemp); granted=$(mktemp); baseline=$(mktemp)
  effective=$(mktemp); unexpected=$(mktemp); missing=$(mktemp)
  echo '{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectRulesReview","spec":{"namespace":"tenant-test"}}' > "$review"
  # --validate=false: client-side validation would run as the impersonated
  # identity, which cannot list CRDs.
  timeout -k 5 30 kubectl create --validate=false -f "$review" -o json \
    --as=e2e-rbac-probe --as-group=system:authenticated --as-group=tenant-test-super-admin > "$granted"
  timeout -k 5 30 kubectl create --validate=false -f "$review" -o json \
    --as=e2e-rbac-probe --as-group=system:authenticated > "$baseline"
  for f in "$granted" "$baseline"; do
    if jq -e "$complete" "$f" > /dev/null; then :; else
      echo "FAIL: the apiserver could not enumerate the tenant-test rules completely:" >&2
      jq -c '.status | {incomplete, evaluationError}' "$f" >&2
      false
    fi
  done
  jq -r "$normalize" "$granted" > "$granted.n"
  jq -r "$normalize" "$baseline" > "$baseline.n"
  yq '.writeVerbs[]' hack/e2e-tenant-super-admin-write-verbs.yaml > "$allowlist"
  LC_ALL=C sort -u -o "$granted.n" "$granted.n"
  LC_ALL=C sort -u -o "$baseline.n" "$baseline.n"
  LC_ALL=C sort -u -o "$allowlist" "$allowlist"
  LC_ALL=C comm -23 "$granted.n" "$baseline.n" > "$effective.n"
  awk "$subsume" "$effective.n" "$effective.n" > "$effective"
  LC_ALL=C comm -23 "$effective" "$allowlist" > "$unexpected"
  LC_ALL=C comm -13 "$effective" "$allowlist" > "$missing"
  if [ -s "$missing" ]; then
    echo "allowlisted but not granted on this cluster:"
    cat "$missing"
  fi
  if [ -s "$unexpected" ]; then
    echo "FAIL: tenant-test-super-admin holds write verbs hack/e2e-tenant-super-admin-write-verbs.yaml does not allow:" >&2
    cat "$unexpected" >&2
    false
  fi
  rm -f "$review" "$allowlist" "$granted" "$granted.n" "$baseline" "$baseline.n" "$effective" "$effective.n" "$unexpected" "$missing"
}

@test "Deletion-protection VAP denies delete on labeled cozystack-version ConfigMap" {
  # Locks down the contract delivered by packages/core/platform/templates/
  # deletion-protection.yaml: a DELETE on any object carrying
  # platform.cozystack.io/no-delete=true is rejected by the
  # ValidatingAdmissionPolicy with the documented message, and the bypass
  # path (remove the label, then delete) succeeds.
  #
  # This covers every regression the PR is meant to prevent in a single
  # pass: capability gate inverted, binding objectSelector mistyped,
  # validationActions flipped Deny→Warn, expression flipped false→true,
  # label-key drift between the binding and the manifests.

  # Preflight: VAP requires Kubernetes 1.30+. Skip on older clusters so
  # the suite stays green where the capability gate intentionally elides
  # the policy. Detect by attempting to fetch the policy by name; if the
  # API is present, the resource will be retrievable, otherwise kubectl
  # exits non-zero on an unknown resource type.
  if ! kubectl api-resources --api-group=admissionregistration.k8s.io \
       2>/dev/null | grep -qw validatingadmissionpolicies; then
    skip "ValidatingAdmissionPolicy API not available on this cluster"
  fi
  kubectl get validatingadmissionpolicy cozystack-no-delete-guardrail

  # The cozystack-version ConfigMap is created with the no-delete label
  # baked in by the chart (templates/cozystack-version.yaml) and is
  # backfilled by the migration on upgrades. Asserting the label is the
  # precondition for the deny check below: if the label is gone the deny
  # will not fire and the test would misreport as a pass on a regressed
  # binding.
  kubectl get configmap cozystack-version -n cozy-system \
    -o jsonpath='{.metadata.labels.platform\.cozystack\.io/no-delete}' \
    | grep -qx 'true'

  # The actual deny check. Capture both stdout+stderr and exit code so a
  # network/auth failure does not silently look like a deny success.
  local output rc
  output=$(kubectl delete configmap cozystack-version -n cozy-system 2>&1) \
    && rc=0 || rc=$?
  echo "kubectl delete exit=$rc, output=$output"
  # Delete MUST have failed: success means the VAP regressed.
  [ "$rc" -ne 0 ]
  # Assert the user-facing deny message is the one this PR ships — guards
  # against expression flipped to "true" or message reworded away from the
  # documented bypass. The CEL message is on one line in the api-server
  # response, so grep for the literal substring with the --namespace flag.
  echo "$output" | grep -q 'Deletion blocked: object carries platform.cozystack.io/no-delete=true'
  echo "$output" | grep -q -- '--namespace'

  # And confirm the ConfigMap is still there — a partial deny that races
  # tombstone creation would also be a regression.
  kubectl get configmap cozystack-version -n cozy-system >/dev/null

  # Bypass path: remove the label, delete must succeed. Re-stamp the label
  # afterward so the cluster ends the test in the same state it started.
  kubectl label configmap cozystack-version -n cozy-system \
    platform.cozystack.io/no-delete- --overwrite
  # Stash the data so we can reconstruct after delete.
  local version
  version=$(kubectl get configmap cozystack-version -n cozy-system \
    -o jsonpath='{.data.version}')
  kubectl delete configmap cozystack-version -n cozy-system
  # A bare `! kubectl get` is vacuous under cozytest's `set -e` (errexit is
  # suppressed for any command whose status is inverted with `!`), so a
  # delete that silently failed would not fail the test. Nor may the absence
  # rest on the exit status alone: `kubectl get` exits 1 for a NotFound and 1
  # for a connection, auth or discovery failure, so an api-server the test
  # cannot reach would read as proof the delete worked. `--ignore-not-found`
  # collapses the NotFound alone into success with empty output, leaving the
  # status free to mean a failed read.
  if ! still_there=$(kubectl get configmap cozystack-version -n cozy-system --ignore-not-found -o name); then
    echo "FAIL: reading the cozystack-version configmap did not answer"; false
  fi
  if [ -n "$still_there" ]; then echo "FAIL: cozystack-version configmap must be gone after delete with the no-delete label removed"; false; fi
  # Reconstruct: declarative apply matches the chart template at
  # packages/core/platform/templates/cozystack-version.yaml — same label set
  # AND the helm.sh/resource-policy: keep annotation that pins the ConfigMap
  # across helm uninstall.
  cat <<EOF | kubectl apply -f -
apiVersion: v1
kind: ConfigMap
metadata:
  name: cozystack-version
  namespace: cozy-system
  labels:
    platform.cozystack.io/no-delete: "true"
  annotations:
    helm.sh/resource-policy: keep
data:
  version: "${version}"
EOF
}

@test "Tenant namespace delete policy refuses a direct delete and keeps the Tenant uninstall" {
  if ! kubectl api-resources --api-group=admissionregistration.k8s.io \
       2>/dev/null | grep -qw validatingadmissionpolicies; then
    skip "ValidatingAdmissionPolicy API not available on this cluster"
  fi
  kubectl get validatingadmissionpolicy cozystack-tenant-namespace-delete-policy
  kubectl get validatingadmissionpolicybinding cozystack-tenant-namespace-delete-policy

  kubectl apply -f - <<EOF
apiVersion: apps.cozystack.io/v1alpha1
kind: Tenant
metadata:
  name: deleteprobe
  namespace: tenant-root
spec: {}
EOF
  timeout 60 sh -ec 'until kubectl get hr/tenant-deleteprobe -n tenant-root >/dev/null 2>&1; do sleep 2; done'
  kubectl wait hr/tenant-deleteprobe -n tenant-root --timeout=1m --for=condition=ready

  local selected output rc still_there
  selected=$(kubectl get namespaces --selector tenant.cozystack.io/tenant-root --field-selector metadata.name=tenant-deleteprobe -o name)
  [ "$selected" = "namespace/tenant-deleteprobe" ]

  output=$(kubectl delete namespace tenant-deleteprobe --dry-run=server 2>&1) && rc=0 || rc=$?
  echo "kubectl delete exit=$rc, output=$output"
  [ "$rc" -ne 0 ]
  echo "$output" | grep -qF "ValidatingAdmissionPolicy 'cozystack-tenant-namespace-delete-policy'"
  echo "$output" | grep -qF 'kubectl delete tenants.apps.cozystack.io deleteprobe --namespace tenant-root.'

  kubectl delete tenants.apps.cozystack.io deleteprobe -n tenant-root --timeout=5m
  kubectl wait namespace/tenant-deleteprobe --for=delete --timeout=5m
  if ! still_there=$(kubectl get namespace tenant-deleteprobe --ignore-not-found -o name); then
    echo "FAIL: reading the tenant-deleteprobe namespace did not answer"; false
  fi
  if [ -n "$still_there" ]; then echo "FAIL: deleting the Tenant must remove its namespace"; false; fi
}
