#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Behavioural tests for packages/system/forklift-operator/images/forklift/
# cluster-domain.sh, the build step that makes the Forklift operator's Ansible
# role use the cluster domain instead of a literal svc.cluster.local.
#
# The script runs inside the operator image build, where a failure only shows
# as a red build. These tests run it over a miniature of the role: the literal
# becomes a variable with an upstream-compatible default, nothing else changes,
# and the build fails loudly when upstream moves the literal or adopts a
# variable of the same name.
#
# For compatibility with the legacy cozytest.sh translator, tests avoid
# run/$status and file-local setup/teardown, and keep bare `}` lines out of test
# bodies. Assertions are direct shell tests.
# Run with: bats hack/forklift-operator-cluster-domain.bats
# -----------------------------------------------------------------------------

load test_helper

SCRIPT="$PWD/packages/system/forklift-operator/images/forklift/cluster-domain.sh"

# make_role DIR — a role tree with the shapes the real one has: a Deployment
# env value, a certificate DNS name, a URL with a port, and an OpenShift route
# host on apps.cluster.local that must stay untouched.
make_role() {
  mkdir -p "$1/defaults" "$1/templates/controller" "$1/templates/cli-download"
  printf 'app_name: forklift\n' > "$1/defaults/main.yml"
  cat > "$1/templates/controller/deployment-controller.yml.j2" <<'YAML'
        - name: API_HOST
          value: {{ inventory_service_name }}.{{ app_namespace }}.svc.cluster.local
        - name: POLICY_AGENT_URL
          value: "https://{{ validation_service_name }}.{{ app_namespace }}.svc.cluster.local:8181"
YAML
  cat > "$1/templates/controller/ca.yml.j2" <<'YAML'
  dnsNames:
  - {{ inventory_service_name }}.{{ app_namespace }}.svc
  - {{ inventory_service_name }}.{{ app_namespace }}.svc.cluster.local
YAML
  cat > "$1/templates/cli-download/route.yml.j2" <<'YAML'
host: {{ cli_download_route_name ~ '-' ~ app_namespace ~ '.apps.cluster.local' }}
YAML
}

@test "replaces every svc.cluster.local with the cluster_domain variable" {
  tmp=$(mktemp -d)
  make_role "$tmp/role"
  sh "$SCRIPT" "$tmp/role"
  ! grep -rq 'svc\.cluster\.local' "$tmp/role"
  grep -qxF '          value: {{ inventory_service_name }}.{{ app_namespace }}.svc.{{ cluster_domain }}' "$tmp/role/templates/controller/deployment-controller.yml.j2"
  grep -qxF '          value: "https://{{ validation_service_name }}.{{ app_namespace }}.svc.{{ cluster_domain }}:8181"' "$tmp/role/templates/controller/deployment-controller.yml.j2"
  grep -qxF '  - {{ inventory_service_name }}.{{ app_namespace }}.svc.{{ cluster_domain }}' "$tmp/role/templates/controller/ca.yml.j2"
  # The short name the migration controller dials stays as it was.
  grep -qxF '  - {{ inventory_service_name }}.{{ app_namespace }}.svc' "$tmp/role/templates/controller/ca.yml.j2"
  rm -rf "$tmp"
}

@test "defaults cluster_domain to cluster.local, so an unset variable behaves as upstream" {
  tmp=$(mktemp -d)
  make_role "$tmp/role"
  sh "$SCRIPT" "$tmp/role"
  grep -qxF 'cluster_domain: "cluster.local"' "$tmp/role/defaults/main.yml"
  grep -qxF 'app_name: forklift' "$tmp/role/defaults/main.yml"
  rm -rf "$tmp"
}

@test "leaves the OpenShift route host and file modes alone" {
  tmp=$(mktemp -d)
  make_role "$tmp/role"
  chmod 0644 "$tmp/role/templates/controller/ca.yml.j2"
  cp "$tmp/role/templates/cli-download/route.yml.j2" "$tmp/route.before"
  sh "$SCRIPT" "$tmp/role"
  cmp "$tmp/route.before" "$tmp/role/templates/cli-download/route.yml.j2"
  [ "$(ls -l "$tmp/role/templates/controller/ca.yml.j2" | cut -c1-10)" = "-rw-r--r--" ]
  ! ls "$tmp/role/templates/controller" | grep -q '\.cluster-domain$'
  rm -rf "$tmp"
}

@test "fails the build when the role no longer carries the literal" {
  tmp=$(mktemp -d)
  make_role "$tmp/role"
  sed 's/svc\.cluster\.local/svc.example/' "$tmp/role/templates/controller/ca.yml.j2" > "$tmp/ca"
  cat "$tmp/ca" > "$tmp/role/templates/controller/ca.yml.j2"
  sed 's/svc\.cluster\.local/svc.example/g' "$tmp/role/templates/controller/deployment-controller.yml.j2" > "$tmp/dep"
  cat "$tmp/dep" > "$tmp/role/templates/controller/deployment-controller.yml.j2"
  rc=0
  sh "$SCRIPT" "$tmp/role" 2>"$tmp/err" || rc=$?
  [ "$rc" -ne 0 ]
  grep -q 're-check this patch' "$tmp/err"
  rm -rf "$tmp"
}

@test "fails the build when upstream already defines cluster_domain" {
  tmp=$(mktemp -d)
  make_role "$tmp/role"
  printf 'cluster_domain: "{{ lookup(\x27env\x27, \x27CLUSTER_DOMAIN\x27) }}"\n' >> "$tmp/role/defaults/main.yml"
  rc=0
  sh "$SCRIPT" "$tmp/role" 2>"$tmp/err" || rc=$?
  [ "$rc" -ne 0 ]
  grep -q 'drop this patch' "$tmp/err"
  # Nothing was rewritten on the way out.
  grep -q 'svc\.cluster\.local' "$tmp/role/templates/controller/ca.yml.j2"
  rm -rf "$tmp"
}

@test "refuses a directory that is not the role" {
  tmp=$(mktemp -d)
  rc=0
  sh "$SCRIPT" "$tmp" 2>"$tmp/err" || rc=$?
  [ "$rc" -ne 0 ]
  grep -q 'is not the forkliftcontroller role' "$tmp/err"
  rm -rf "$tmp"
}
