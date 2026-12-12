# Wayfinder – Adaptive Peer Selection for Kubernetes Image Distribution

Wayfinder is a Go-based project that intelligently selects the best available Kubernetes worker node to distribute container images using peer-to-peer transfer.

Instead of always fetching images from an upstream registry, Wayfinder checks available peers and selects one based on network and node conditions.

## Key Features

- **Adaptive Peer Selection:** Selects peers using latency, CPU/memory load, active transfers, packet loss, and locality.
- **Peer-to-Peer Distribution:** Retrieves available container images from worker nodes.
- **Registry Fallback:** Falls back to the upstream registry when peer distribution is unavailable.
- **Kubernetes Integration:** Uses node-level agents and containerd registry mirror configuration.

## Tech Stack

`Go` · `Kubernetes` · `Docker` · `Kind` · `containerd` · `OCI` · `REST API` · `Prometheus`

## Architecture

1. A Kubernetes pod requests a container image.
2. The node's Wayfinder agent checks its local image cache.
3. If the image is missing, the peer-selection engine evaluates available nodes.
4. The selected peer serves the image.
5. Wayfinder verifies the image content and makes it available to containerd.
6. If peer distribution fails, it falls back to the upstream registry.

## Demo Results

Tested on a three-node Kind Kubernetes cluster.

**Demonstrated successfully:**
- Two worker nodes already contained the requested image.
- The control-plane node initially had no copy.
- A normal `kubectl apply` triggered the image pull.
- Wayfinder selected `wayfinder-worker2` as the peer.
- The image was transferred successfully.
- The container completed execution with exit code `0`.

### 1. Peer Selection and Successful Distribution

![Peer Selection](docs/screenshots/01-peer-selection-and-pass.png)

### 2. Container Execution

![Container Execution](docs/screenshots/02-container-execution.png)

## Run the Demo

```powershell
powershell -ExecutionPolicy Bypass -File ".\scripts\demo-peer-distribution.ps1"
```

## Project Structure

- `cmd/` – Application entry points
- `internal/` – Peer selection, agents, transfer, and monitoring
- `deploy/` – Kubernetes deployment manifests
- `scripts/` – Build, setup, and demo scripts
- `docs/` – Architecture, algorithm, experiments, and technical documentation

## Current Limitations

- Research prototype, not production-ready.
- Requires workloads to use the Wayfinder registry hostname.
- Authentication and TLS are not implemented.


