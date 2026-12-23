#!/usr/bin/env bash
# Verify that the defaults the ApplicationDefinition schema of a chart
# applies agree with the chart's own values.yaml.
#
# cozystack-api applies the schema's defaults to an application's spec, and
# the HelmRelease carries the result over the chart's values.yaml. A default
# set in one and not kept in step with the other means the same application
# renders differently depending on the way it was created: a tenant module
# from Tenant spec.modules.<module> gets the schema's value, the chart's own
# tests and a release written without it get values.yaml's. The check
# applies the schema's defaults to an empty spec, the way the apiserver's
# structural defaulting does (a parent's default first, then its children's,
# into objects and array items), and requires every defaulted path to equal
# the value values.yaml holds there.
#
# Usage: hack/check-schema-defaults.sh [chart-dir...]
# With no arguments it checks the charts of the tenant modules, the kinds in
# the module table of internal/controller/tenantclaim/modules.go. A chart's
# ApplicationDefinition is the file its Makefile passes hack/update-crd.sh as
# OUT, else packages/system/<chart>-rd/cozyrds/<chart>.yaml.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

# defaults(schema; value) applies schema defaults to value.
# within(a; b) holds when every path of a is in b with an equal value.
read -r -d '' JQ <<'EOF' || true
def defaults($s; $v):
  ( if $v == null and ($s | has("default")) then $s.default else $v end ) as $w
  | if ($w | type) == "object" and ($s.properties | type) == "object" then
      reduce ($s.properties | keys[]) as $k ($w;
        defaults($s.properties[$k]; .[$k]) as $d
        | if $d == null then . else .[$k] = $d end)
    elif ($w | type) == "array" and ($s.items | type) == "object" then
      [ $w[] | defaults($s.items; .) ]
    else $w end;
def within($a; $b):
  if ($a | type) == "object" then
    ($b | type) == "object" and all($a | keys[]; . as $k | within($a[$k]; $b[$k]))
  elif ($a | type) == "array" then
    ($b | type) == "array" and ($a | length) == ($b | length)
    and all(range(0; $a | length); . as $i | within($a[$i]; $b[$i]))
  elif ($a | type) != ($b | type) and (($a | type) == "number" or ($b | type) == "number") then
    # An int-or-string quantity: 1 and "1" are the same value.
    ($a | tostring) == ($b | tostring)
  else $a == $b end;
def mismatches($a; $b; $path):
  if ($a | type) == "object" and ($b | type) == "object" then
    $a | keys[] as $k | mismatches($a[$k]; $b[$k]; $path + [$k])
  elif within($a; $b) then empty
  else {path: ($path | map(tostring) | join(".")), schema: $a, values: $b} end;
defaults($schema; {}) as $d
| ($values | with_entries(select(.key | startswith("_") | not))) as $v
| mismatches($d; $v; [])
| "\(.path): schema default \(.schema | tojson), values.yaml \(.values | tojson)"
EOF

# rd_of prints the ApplicationDefinition file of a chart.
rd_of() {
  local chart=$1 name out
  name=$(yq -r '.name' "$chart/Chart.yaml")
  out=$(sed -n 's/.*OUT=\([^ ]*\).*/\1/p' "$chart/Makefile" 2>/dev/null | head -n1)
  if [ -n "$out" ]; then
    case "$out" in
      /*) echo "$out" ;;
      *) echo "$chart/$out" ;;
    esac
  else
    echo "packages/system/$name-rd/cozyrds/$name.yaml"
  fi
}

charts=("$@")
kinds=()
if [ ${#charts[@]} -eq 0 ]; then
  mapfile -t kinds < <(sed -n 's/.*Key: "[a-z]*", Kind: "\([A-Za-z]*\)".*/\1/p' internal/controller/tenantclaim/modules.go)
  if [ ${#kinds[@]} -eq 0 ]; then
    echo "FAIL: no module kinds found in internal/controller/tenantclaim/modules.go" >&2
    exit 1
  fi
  for c in packages/apps/*/ packages/extra/*/; do
    charts+=("${c%/}")
  done
fi

fail=0
checked=0
declare -A seen=()
for chart in "${charts[@]}"; do
  [ -f "$chart/Chart.yaml" ] && [ -f "$chart/values.yaml" ] || continue
  rd=$(rd_of "$chart")
  [ -f "$rd" ] || continue
  kind=$(yq -r '.spec.application.kind // ""' "$rd")
  if [ ${#kinds[@]} -gt 0 ]; then
    case " ${kinds[*]} " in *" $kind "*) ;; *) continue ;; esac
  fi
  schema=$(yq -r '.spec.application.openAPISchema // ""' "$rd")
  [ -n "$schema" ] || continue
  checked=$((checked + 1))
  seen[$kind]=1
  if ! out=$(jq -nr --argjson schema "$schema" --argjson values "$(yq -o json '. // {}' "$chart/values.yaml")" "$JQ" 2>&1); then
    echo "FAIL: $rd: $out" >&2
    fail=1
    continue
  fi
  if [ -n "$out" ]; then
    while IFS= read -r line; do
      echo "FAIL: $chart ($rd) $line" >&2
    done <<<"$out"
    fail=1
  fi
done

# A module kind with an ApplicationDefinition must have been checked; one
# without (Gateway, whose values the controller derives) has no schema
# defaults to drift.
for kind in "${kinds[@]}"; do
  [ -z "${seen[$kind]:-}" ] || continue
  for rd in packages/system/*-rd/cozyrds/*.yaml; do
    if [ "$(yq -r '.spec.application.kind // ""' "$rd")" = "$kind" ]; then
      echo "FAIL: $rd defines the module kind $kind, but no chart was paired with it" >&2
      fail=1
    fi
  done
done
if [ "$checked" -eq 0 ]; then
  echo "FAIL: no chart with an ApplicationDefinition was checked" >&2
  exit 1
fi
if [ "$fail" -ne 0 ]; then
  echo "Regenerate the schema from values.yaml (make generate in the chart) or align the two." >&2
  exit 1
fi
echo "schema defaults agree with values.yaml in $checked charts"
