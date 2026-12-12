#!/usr/bin/env bash
# Validate the Wayfinder Kubernetes manifests and report exactly which checks ran.
#
# Levels of validation:
#   1. YAML syntax and document structure
#   2. structural assertions (labels, selectors, RBAC, probes, security context,
#      ConfigMap, Service, DaemonSet)
#   3. kubectl client-side decode, when kubectl is installed
#
# A live cluster deployment is NOT performed here. Use scripts/create-kind-cluster.sh
# followed by `kubectl apply -f deploy/kubernetes/` for a real deployment.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$REPO_ROOT"

MANIFEST_DIR="deploy/kubernetes"
REPORT_JSON="results/manifest-validation.json"
PYTHON_BIN="${PYTHON_BIN:-}"

usage() {
  cat <<'EOF'
Usage: validate-manifests.sh [options]

  --dir DIR        manifest directory (default: deploy/kubernetes)
  --json PATH      machine-readable report path (default: results/manifest-validation.json)
  --skip-kubectl   skip the client-side kubectl decode
  -h, --help       show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dir) MANIFEST_DIR="$2"; shift 2 ;;
    --json) REPORT_JSON="$2"; shift 2 ;;
    --skip-kubectl) SKIP_KUBECTL="true"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if [[ -z "$PYTHON_BIN" ]]; then
  for candidate in python3 python py; do
    if command -v "$candidate" >/dev/null 2>&1; then
      if "$candidate" -c "import yaml" >/dev/null 2>&1; then
        PYTHON_BIN="$candidate"
        break
      fi
    fi
  done
fi
if [[ -z "$PYTHON_BIN" ]]; then
  echo "a python interpreter with PyYAML is required (pip install pyyaml)" >&2
  exit 1
fi

ARGS=(--dir "$MANIFEST_DIR" --json "$REPORT_JSON")
if [[ "${SKIP_KUBECTL:-false}" == "true" ]]; then
  ARGS+=(--skip-kubectl)
fi
"$PYTHON_BIN" "$SCRIPT_DIR/validate-manifests.py" "${ARGS[@]}"

# The kind cluster config is validated as YAML too, because a malformed config
# would otherwise only fail at cluster creation time.
if [[ -f "$SCRIPT_DIR/kind-config.yaml" ]]; then
  echo
  echo "kind cluster config: $SCRIPT_DIR/kind-config.yaml"
  "$PYTHON_BIN" - "$SCRIPT_DIR/kind-config.yaml" <<'PY'
import sys, yaml
with open(sys.argv[1], encoding="utf-8") as handle:
    config = yaml.safe_load(handle)
nodes = config.get("nodes") or []
roles = [n.get("role") for n in nodes]
print(f"  nodes: {len(nodes)} roles={roles}")
assert nodes, "kind config declares no nodes"
assert len(nodes) >= 2, "a multi-node prototype cluster needs at least two nodes"
print("  ok: kind config parses and declares a multi-node cluster")
PY
fi
