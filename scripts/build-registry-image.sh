#!/usr/bin/env bash
# Build the Wayfinder OCI registry image and publish it onto the Kind network so
# that every Kind node can pull from it by container name.
#
# This is the Checkpoint 1 path:
#   Kind node -> containerd -> wayfinder-registry:5000 -> wayfinder/fixture:v1
#
# Why a container and not a host process: the registry must be reachable from
# every node's network namespace. A registry bound to 127.0.0.1 is invisible
# from the nodes, and on Docker Desktop the Docker bridge gateway (172.18.0.1)
# is not reachable from the Windows host either. Running the registry as a
# container on the "kind" network makes it reachable by name from all nodes.
#
# Usage:  scripts/build-registry-image.sh [image-tag]
set -euo pipefail

# Git Bash on Windows rewrites arguments that look like absolute POSIX paths
# into Windows paths. Nothing here should be translated, so turn it off.
export MSYS_NO_PATHCONV=1
export MSYS2_ARG_CONV_EXCL='*'

cd "$(dirname "$0")/.."

IMAGE_TAG="${1:-wayfinder-registry:dev}"
CONTAINER_NAME="${CONTAINER_NAME:-wayfinder-registry}"
PORT="${PORT:-5000}"
CONTENT_VOLUME="${CONTENT_VOLUME:-wayfinder-registry-content}"

# A statically linked binary lets the image use FROM scratch, so this builds
# without pulling any base image.
echo "==> cross-compiling the registry for linux/amd64"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w" -o wayfinder-registry ./cmd/wayfinder-registry

echo "==> building $IMAGE_TAG (FROM scratch, no base image pulled)"
docker build -f cmd/wayfinder-registry/Dockerfile -t "$IMAGE_TAG" .

echo "==> restarting $CONTAINER_NAME on the kind network"
docker rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
docker run -d \
  --name "$CONTAINER_NAME" \
  --network kind \
  --restart unless-stopped \
  "$IMAGE_TAG" \
  -listen "0.0.0.0:$PORT" \
  -root /var/lib/wayfinder/content \
  -seed-fixture \
  -verbose

echo "==> waiting for the registry to bind"
for _ in $(seq 1 30); do
  if docker logs "$CONTAINER_NAME" 2>&1 | grep -q 'registry listening'; then
    break
  fi
  sleep 1
done

docker logs "$CONTAINER_NAME" 2>&1 | grep -E 'registry listening|seeded|available image'

# Prove reachability from each node before anyone tries to configure containerd.
# A failure here is the single most common cause of a "connection refused" pull.
echo
echo "==> reachability from each kind node"
for node in $(docker ps --filter label=io.x-k8s.kind.cluster --format '{{.Names}}'); do
  code=$(docker exec "$node" \
    curl -sS -o /dev/null -w '%{http_code}' --max-time 8 "http://$CONTAINER_NAME:$PORT/v2/" \
    2>/dev/null || echo 000)
  printf '  %-28s http://%s:%s/v2/ -> %s\n' "$node" "$CONTAINER_NAME" "$PORT" "$code"
  if [ "$code" != "200" ]; then
    echo "ERROR: $node cannot reach the registry." >&2
    exit 1
  fi
done

echo
echo "Registry is up. Next: scripts/configure-kind-registry.sh"
