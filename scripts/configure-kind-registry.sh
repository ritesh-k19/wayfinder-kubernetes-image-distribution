#!/usr/bin/env bash
# Point every Kind node's containerd at the Wayfinder OCI registry, then prove a
# real image pull through it.
#
# This is the only containerd configuration Wayfinder needs. It is deliberately
# minimal: one directory and one appended config block per node, both trivially
# reversible from config.toml.wayfinder-backup.
#
# containerd 2.x detail that matters: per-host registry settings live in
# certs.d/<host>:<port>/hosts.toml, and containerd only reads that directory
# when plugins."io.containerd.cri.v1.images".registry.config_path is set. In
# 2.x that value is empty by default, so it has to be set explicitly. Verified
# against containerd 2.3.4 in this cluster.
#
# Usage:  scripts/configure-kind-registry.sh
set -euo pipefail

# Git Bash on Windows rewrites any argument that looks like an absolute POSIX
# path into a Windows path, which would turn /etc/containerd/config.toml into
# C:/Program Files/Git/etc/containerd/config.toml. Every path in this script is
# meant for inside the node, so path conversion must be off.
export MSYS_NO_PATHCONV=1
export MSYS2_ARG_CONV_EXCL='*'

cd "$(dirname "$0")/.."

CONTAINER_NAME="${CONTAINER_NAME:-wayfinder-registry}"
PORT="${PORT:-5000}"
REGISTRY_HOST="${REGISTRY_HOST:-$CONTAINER_NAME:$PORT}"
IMAGE="${IMAGE:-$REGISTRY_HOST/wayfinder/fixture:v1}"
CERTS_DIR="/etc/containerd/certs.d/$REGISTRY_HOST"
BACKUP="/etc/containerd/config.toml.wayfinder-backup"

HOSTS_TOML=$(cat <<EOF
# Wayfinder OCI registry, configured as a read-only local mirror.
#
# The registry runs as a container on the Kind Docker network, so it is
# addressed by container name rather than 127.0.0.1. Each Kind node has its own
# network namespace: a registry bound on one node's loopback is invisible from
# the others, and 127.0.0.1 inside a container is that container alone.
#
# "server" and the host key must agree, because the host key is what containerd
# matches the request against.
server = "http://$REGISTRY_HOST"

[host."http://$REGISTRY_HOST"]
  # "pull" and "resolve" are all a node needs to consume images. "push" is
  # deliberately absent: this registry is read-only.
  capabilities = ["pull", "resolve"]
EOF
)

CONFIG_SNIPPET=$(cat <<'EOF'


# --- Wayfinder OCI registry (MVP: read-only local mirror) -----------------
# The Wayfinder registry is reached by container name on the Kind Docker
# network. Per-host settings live in certs.d/<host>:<port>/hosts.toml, which
# containerd only reads when config_path is set. containerd 2.x does not default
# it, so it is set explicitly here.
[plugins."io.containerd.cri.v1.images".registry]
  config_path = "/etc/containerd/certs.d"
EOF
)

# The two config files are piped into the node over stdin rather than staged on
# the host and copied with "docker cp". That keeps every path in this script
# inside the node, which is what makes it work unchanged from Git Bash on
# Windows, from WSL, and from Linux.
for node in $(docker ps --filter label=io.x-k8s.kind.cluster --format '{{.Names}}'); do
  echo "==> configuring $node"

  if ! docker exec "$node" test -f "$BACKUP"; then
    docker exec "$node" cp /etc/containerd/config.toml "$BACKUP"
    echo "    backed up config.toml -> $BACKUP"
  fi

  docker exec "$node" mkdir -p "$CERTS_DIR"
  printf '%s\n' "$HOSTS_TOML" \
    | docker exec -i "$node" sh -c "cat > $CERTS_DIR/hosts.toml"
  docker exec "$node" chmod 644 "$CERTS_DIR/hosts.toml"

  # Only append the config block once, so re-running this script is safe.
  #
  # The check runs inside the node rather than as a separate "docker exec grep".
  # A duplicate TOML table makes containerd refuse to start, so the marker used
  # here is "certs.d": quote-free and space-free, so no shell or caller can mangle
  # it into a pattern that silently matches nothing.
  outcome=$(printf '%s\n' "$CONFIG_SNIPPET" | docker exec -i "$node" sh -c \
    'if grep -q certs.d /etc/containerd/config.toml; then echo ALREADY_PRESENT; else cat >> /etc/containerd/config.toml && echo APPENDED; fi')
  case "$outcome" in
    *APPENDED*)
      echo "    appended config_path to config.toml" ;;
    *ALREADY_PRESENT*)
      echo "    config.toml already patched, skipping append" ;;
    *)
      echo "ERROR: could not update config.toml on $node: $outcome" >&2
      exit 1 ;;
  esac

  docker exec "$node" systemctl restart containerd
  sleep 6
  state=$(docker exec "$node" systemctl is-active containerd)
  echo "    containerd: $state"
  [ "$state" = "active" ] || { echo "ERROR: containerd not active on $node" >&2; exit 1; }

  effective=$(docker exec "$node" containerd config dump 2>/dev/null \
    | grep -A1 "cri.v1.images'.registry" | tail -1 | tr -d ' ')
  echo "    effective: $effective"
done

echo
echo "==> cold pull on every node (image and blobs deleted first)"
for node in $(docker ps --filter label=io.x-k8s.kind.cluster --format '{{.Names}}'); do
  docker exec "$node" crictl rmi "$IMAGE" >/dev/null 2>&1 || true
  # Deleting the blobs too is what forces a real network fetch. Without this the
  # pull short-circuits on containerd's local content store and never contacts
  # the registry, which makes the test pass without proving anything.
  for d in $(docker logs wayfinder-registry 2>&1 \
      | grep 'seeded deterministic fixture image' | tail -1 \
      | sed -n 's/.*"manifest_digest":"\([^"]*\)".*/\1/p'); do
    docker exec "$node" sh -c "ctr -n k8s.io content rm $d" >/dev/null 2>&1 || true
  done
  docker exec "$node" sh -c 'ctr -n k8s.io content prune references' >/dev/null 2>&1 || true

  result=$(docker exec "$node" crictl pull "$IMAGE" 2>&1 | tr -d '\r' | tail -1)
  printf '  %-28s %s\n' "$node" "$result"
done

echo
echo "==> what the Wayfinder registry actually served"
docker logs wayfinder-registry 2>&1 | grep 'served content' | tail -9

echo
echo "Done. Verify with: kubectl get nodes"
