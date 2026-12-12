#!/usr/bin/env bash
set -euo pipefail

CLUSTER_NAME="${CLUSTER_NAME:-wayfinder}"

command -v kind >/dev/null 2>&1 || {
  echo "kind is required; see the prerequisites in README.md" >&2
  exit 1
}

clusters="$(kind get clusters 2>/dev/null || true)"
if ! grep -Fxq "$CLUSTER_NAME" <<<"$clusters"; then
  echo "Kind cluster '$CLUSTER_NAME' does not exist; nothing to delete."
  exit 0
fi

kind delete cluster --name "$CLUSTER_NAME"
echo "Deleted Kind cluster '$CLUSTER_NAME'."
