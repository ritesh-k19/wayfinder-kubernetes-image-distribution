#!/usr/bin/env bash
set -euo pipefail

# Create the local cluster used by the Wayfinder prototype and load the
# already-built agent image into Kind. Build the image first with:
#   docker build -t wayfinder-agent:dev .
# If WAYFINDER_IMAGE is overridden, update the DaemonSet image reference too.
# Default equivalent: kind create cluster --name wayfinder --config scripts/kind-config.yaml
SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(dirname "$SCRIPT_DIR")"
CLUSTER_NAME="${CLUSTER_NAME:-wayfinder}"
WAYFINDER_IMAGE="${WAYFINDER_IMAGE:-wayfinder-agent:dev}"
KIND_CONFIG="${KIND_CONFIG:-${ROOT_DIR}/scripts/kind-config.yaml}"

command -v kind >/dev/null 2>&1 || {
  echo "kind is required; see the prerequisites in README.md" >&2
  exit 1
}
command -v docker >/dev/null 2>&1 || {
  echo "docker is required; see the prerequisites in README.md" >&2
  exit 1
}

if ! docker image inspect "$WAYFINDER_IMAGE" >/dev/null 2>&1; then
  echo "Image '$WAYFINDER_IMAGE' was not found. Build it with:" >&2
  echo "  docker build -t '$WAYFINDER_IMAGE' ." >&2
  exit 1
fi

clusters="$(kind get clusters 2>/dev/null || true)"
if ! grep -Fxq "$CLUSTER_NAME" <<<"$clusters"; then
  kind create cluster --name "$CLUSTER_NAME" --config "$KIND_CONFIG" --wait 120s
else
  echo "Kind cluster '$CLUSTER_NAME' already exists; reusing it."
fi

kind load docker-image "$WAYFINDER_IMAGE" --name "$CLUSTER_NAME"
echo "Kind cluster '$CLUSTER_NAME' is ready with image '$WAYFINDER_IMAGE' loaded."
