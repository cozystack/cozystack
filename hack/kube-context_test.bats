#!/usr/bin/env bats

load test_helper

@test "an explicit management context requires no ambient kubeconfig" {
  . hack/e2e-chainsaw/_lib/kube-context.sh
  unset KUBECONFIG
  [ "$(cozy_kube_context named-context)" = named-context ]
}

@test "the management context comes only from the explicitly supplied file" {
  . hack/e2e-chainsaw/_lib/kube-context.sh
  context_tmp=$(mktemp -d)
  printf 'current-context: file-context\n' > "$context_tmp/config"
  [ "$(KUBECONFIG="$context_tmp/config" cozy_kube_context)" = file-context ]
  [ "$(KUBECONFIG=/missing cozy_kube_context '' "$context_tmp/config")" = file-context ]
  rm -rf "$context_tmp"
}

@test "missing and merged kubeconfig inputs refuse without ambient fallback" {
  . hack/e2e-chainsaw/_lib/kube-context.sh
  for file in '' /missing/context '/one/config:/another/config'; do
    if KUBECONFIG="$file" cozy_kube_context; then
      echo 'an absent or unsupported kubeconfig was accepted' >&2
      false
    fi
  done
}

@test "an empty absent or non-string current-context refuses" {
  . hack/e2e-chainsaw/_lib/kube-context.sh
  context_tmp=$(mktemp -d)
  for value in '""' null false 123 '[]' '{}'; do
    printf 'current-context: %s\n' "$value" > "$context_tmp/config"
    if KUBECONFIG="$context_tmp/config" cozy_kube_context; then
      echo 'an invalid current-context was accepted' >&2
      false
    fi
  done
  printf 'apiVersion: v1\n' > "$context_tmp/config"
  if KUBECONFIG="$context_tmp/config" cozy_kube_context; then
    echo 'a missing current-context was accepted' >&2
    false
  fi
  rm -rf "$context_tmp"
}

@test "the sandbox image carries the yq v4 syntax used for context selection" {
  grep -q 'mikefarah/yq/releases/download/v4\.' packages/core/testing/images/e2e-sandbox/Dockerfile
  . hack/e2e-chainsaw/_lib/kube-context.sh
  context_tmp=$(mktemp -d)
  printf 'current-context: "quoted-context"\n' > "$context_tmp/config"
  [ "$(KUBECONFIG="$context_tmp/config" cozy_kube_context)" = quoted-context ]
  rm -rf "$context_tmp"
}
