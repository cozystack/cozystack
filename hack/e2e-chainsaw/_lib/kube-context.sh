# Resolve a management context without reading the ambient kubeconfig. The
# caller may name a context explicitly, otherwise it must supply one file.
cozy_kube_context() {
  if [ -n "${1:-}" ]; then
    printf '%s\n' "$1"
    return 0
  fi
  cozy_context_file="${2:-${KUBECONFIG:-}}"
  case "$cozy_context_file" in
    '') echo 'management context: pass an explicit context or KUBECONFIG file' >&2; return 1 ;;
    *:*) echo 'management context: KUBECONFIG lists are unsupported; pass one file or an explicit context' >&2; return 1 ;;
  esac
  if [ ! -f "$cozy_context_file" ]; then
    echo 'management context: the explicit KUBECONFIG file does not exist' >&2
    return 1
  fi
  if ! command -v yq >/dev/null 2>&1; then
    echo 'management context: yq v4 is required to read the explicit KUBECONFIG file' >&2
    return 1
  fi
  cozy_context_value=$(yq --exit-status --unwrapScalar '."current-context" | select(tag == "!!str")' "$cozy_context_file" 2>/dev/null) || {
    echo 'management context: the explicit KUBECONFIG has no string current-context' >&2
    return 1
  }
  if [ -z "$cozy_context_value" ]; then
    echo 'management context: the explicit KUBECONFIG current-context is empty' >&2
    return 1
  fi
  printf '%s\n' "$cozy_context_value"
}
