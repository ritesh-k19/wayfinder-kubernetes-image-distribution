# Wayfinder: Adaptive Peer Selection for Kubernetes

Wayfinder is a Go research prototype that investigates one narrow question:

> When peer nodes and network conditions change, does choosing a peer based on
> **measured** telemetry beat choosing the first or a random available peer?

It is built as a placement-quality engineering project: a small, readable
selection algorithm, a Kubernetes prototype that produces scored peer
recommendations, real local HTTP transfer experiments, a controlled
baseline comparison, and Prometheus metrics.

A normal Kubernetes image pull can be routed through it. containerd is pointed at
each node's Wayfinder agent using its standard mirror mechanism, and on a cache
miss the agent selects a peer, fetches the image, verifies every object by
SHA-256, and serves it. See
[docs/containerd-integration.md](docs/containerd-integration.md).

**Wayfinder is not an image-distribution system.** It does not intercept the CRI
and it does not redirect other registries; a workload must name Wayfinder's
registry host to be routed through it. See
[docs/limitations.md](docs/limitations.md) for the full boundary list.

---

## Problem

Kubernetes nodes pull the same container layers repeatedly. A node that already
holds an image is a far cheaper source than the upstream registry, but picking
*which* peer to fetch from is usually a static or random choice.

That choice degrades as conditions change:

- A node under CPU or memory pressure hashes and serves more slowly.
- A node already serving many transfers queues new ones.
- A node with a congested path or lossy link collapses throughput.
- A node disappears, is evicted, or becomes unreachable.

A first-available or random policy cannot react to any of that. An adaptive
policy can, if it has current telemetry and a defensible way to combine it.
Wayfinder exists to build that policy and to **measure** whether it helps.

## Existing prior art

This is not a new idea in a vacuum. P2P and content-addressed image distribution
are well established, and the following systems already reduce registry
bandwidth significantly:

- **Dragonfly** and **Kraken**: P2P image distribution integrated with container
  runtimes, with their own peer selection, chunking, and prefetch strategies.
- **containerd / CRI-O** native caching and registry mirrors, plus the
  `stargz` and `soci` snapshotting approaches that reduce pull latency.
- **IPFS**-style and BitTorrent-style content distribution in general.

Those systems solve a larger problem: they own the fetch path, the chunk
protocol, and the trust model. Wayfinder does not compete with them and makes no
claim about them. It deliberately stays on one axis, **which peer to select
given observed conditions**, and it accepts that a real deployment would
plausibly delegate the fetch to an existing system while using Wayfinder's
policy for the decision.

## Wayfinder's contribution

The contribution is **an adaptive peer-selection policy plus the experiments
that evaluate it honestly**. Concretely:

1. A single, explainable, lower-is-better scoring engine over latency, load,
   concurrent transfers, packet loss, and locality, with explicit eligibility
   gates and a documented registry-fallback rule.
2. A Kubernetes prototype that runs one agent per node, exchanges telemetry, and
   returns a scored recommendation with a full per-factor breakdown.
3. A transfer experiment layer that performs **real** HTTP transfers with
   checksum verification, so selection quality can be measured rather than
   asserted.
4. A dynamic adaptation study and a controlled baseline comparison that report
   scenarios where adaptive selection **lost** as well as where it won.
5. Low-cardinality Prometheus metrics and an optional Grafana dashboard, with
   no added module dependencies.

Documentation index: [architecture](docs/architecture.md) ·
[algorithm](docs/algorithm.md) · [experiment](docs/experiment.md) ·
[benchmark](docs/benchmark.md) · [limitations](docs/limitations.md) ·
[networking experiments](docs/networking-experiments.md) ·
[monitoring](deploy/monitoring/README.md)

---

## Architecture

Five layers, strictly layered downwards. Only the Kubernetes boundary uses a
third-party dependency (`client-go`); everything else, including the Prometheus
exposition format, is the Go standard library.

| Layer | Package | Responsibility |
| --- | --- | --- |
| L1 Scoring | `internal/scoring`, `internal/models` | The one selection algorithm and its shared types |
| L2 Kubernetes | `internal/agent`, `internal/k8s` | DaemonSet agent, discovery, peer table, HTTP API |
| L3 Transfer | `internal/transfer` | HTTP image server, downloader, executor, experiment reports |
| L4 Observability | `internal/observability` | Prometheus text exposition, shared by L1-L3 |
| L5 Experiments | `internal/bench`, `cmd/` | Dynamic adaptation study and controlled benchmark |

Because `internal/scoring` never imports a higher layer, the simulator, the
Kubernetes agent, the dynamic experiment, and the benchmark all produce
identical selection decisions for identical inputs. Full detail, including data
flows, is in [docs/architecture.md](docs/architecture.md).

### Container images go through Wayfinder automatically

A normal Kubernetes image pull can be routed through Wayfinder, with no manual
step. containerd is configured, using its standard `certs.d` mirror mechanism, to
treat each node's own Wayfinder agent as a registry host. On a manifest cache
miss the agent runs the **existing** peer-selection engine, fetches from the
chosen peer, verifies every object by SHA-256, and serves the result. containerd
then pulls and unpacks normally.

```text
kubectl apply -> kubelet -> CRI -> containerd -> Wayfinder agent on that node
             -> cache miss -> scoring engine picks a peer -> verified fetch
             -> agent serves -> container starts
```

The scoring algorithm, the peer-selection logic, the OCI verification and the
registry fallback are all unchanged. What is new is a single pull-through handler
(`internal/agent/pullthrough.go`) that wraps the agent's existing OCI endpoint and
satisfies a miss from a peer. The design, the rejected alternatives, the
containerd configuration and the measured results are in
[docs/containerd-integration.md](docs/containerd-integration.md).

## Algorithm

1. **Eligibility gates** run first. A peer must hold the requested image and
   must not be `UNHEALTHY`. `DEGRADED` peers stay eligible but take a flat
   penalty. Ineligibility is always recorded with a reason.
2. **Normalization** maps each factor into `[0, 1]`: latency over a 200 ms
   reference, CPU and memory averaged over 100%, concurrent transfers over a
   reference of 10, packet loss over 20%, and locality as an ordinal tier.
3. **Weighted sum, lower is better:**

   ```text
   score = w.latency*normLatency + w.load*normLoad + w.transfers*normTransfers
         + w.packetLoss*normPacketLoss + w.locality*normLocality + healthPenalty
   ```

   Default weights are latency 1.0, load 0.8, transfers 1.2, packet loss 1.5,
   locality 0.5, and a degraded penalty of 2.0. **These weights are
   experimental**, configurable, and not calibrated.
4. **Selection** is the lowest total score. If no peer is eligible, or the best
   score exceeds the configured fallback threshold, the result is an explicit
   registry fallback.
5. **Explainability**: every decision returns the full breakdown and a reason
   such as `lower estimated peer selection score (lower latency, lower host
   load)`.

The score is an *estimated peer selection score*, not a predicted transfer time.
The recorded experiment shows those can diverge sharply. Details and the full
math are in [docs/algorithm.md](docs/algorithm.md).

---

## Setup

**Requirements**

- Go 1.27+ (the module directive is `go 1.27.0`)
- Python 3 with `matplotlib` for charts only: `python -m pip install matplotlib`
- Docker, [kind](https://kind.sigs.k8s.io/), and `kubectl` only for the
  Kubernetes prototype

**Run everything from a clean checkout**

```bash
git clone <this repository> wayfinder && cd wayfinder

# 1. Build and test
go build ./...
go test ./...
go vet ./...
gofmt -l .

# 2. Generate a test image (10 MiB)
bash scripts/generate-test-image.sh test-image.bin 10
# PowerShell:
.\scripts\generate-test-image.ps1 -Output test-image.bin -SizeMB 10

# 3. Static Kubernetes manifest validation (no cluster needed)
bash scripts/validate-manifests.sh
# PowerShell:
powershell -ExecutionPolicy Bypass -File scripts/validate-manifests.ps1

# 4. Dynamic adaptation experiment
powershell -ExecutionPolicy Bypass -File scripts/run-dynamic-experiment.ps1
# or: bash scripts/run-dynamic-experiment.sh

# 5. Controlled baseline vs Wayfinder benchmark
powershell -ExecutionPolicy Bypass -File scripts/run-benchmark.ps1
# or: bash scripts/run-benchmark.sh

# 6. Optional: the Phase 1 simulator
go run ./cmd/wayfinder
```

**Run the Kubernetes prototype** (needs a working container runtime):

```bash
docker build -t wayfinder-agent:dev .
bash scripts/create-kind-cluster.sh
kubectl apply -f deploy/kubernetes/
kubectl -n wayfinder rollout status daemonset/wayfinder-agent --timeout=180s

POD=$(kubectl -n wayfinder get pod -l app=wayfinder -o jsonpath='{.items[0].metadata.name}')
kubectl -n wayfinder port-forward "pod/${POD}" 8080:8080

curl http://127.0.0.1:8080/healthz
curl http://127.0.0.1:8080/readyz
curl http://127.0.0.1:8080/peers
curl http://127.0.0.1:8080/metrics
curl -X POST http://127.0.0.1:8080/select-peer \
  -H 'Content-Type: application/json' \
  -d '{"image":"registry.k8s.io/pause:3.10"}'
```

Selection through the API is **advisory**: the response is advice, and nothing
acts on it. Selecting a peer for an actual image pull is not advisory, because
the agent's OCI endpoint acts on it itself. Both use the same engine. Teardown is
`bash scripts/delete-kind-cluster.sh`.

**Route normal image pulls through Wayfinder** (three-node cluster, agent already
running):

```powershell
# 1. Point every node's containerd at that node's own Wayfinder agent.
#    Sets certs.d/wayfinder.local:8080/hosts.toml, adds a stable loopback name,
#    and sets the containerd 2.x config_path. Idempotent.
powershell -ExecutionPolicy Bypass -File scripts/configure-wayfinder-containerd.ps1

# 2. Seed two nodes with a real image, confirm the third holds nothing, then
#    apply a pod. The image is served by a peer; no Wayfinder API is called.
powershell -ExecutionPolicy Bypass -File scripts/demo-peer-distribution.ps1

# 3. Failure cases: the selected peer made unreachable, and an image no peer
#    holds. Both still start a container.
powershell -ExecutionPolicy Bypass -File scripts/demo-failure-fallback.ps1
```

A workload then pulls through Wayfinder by naming the host:

```yaml
image: wayfinder.local:8080/library/nginx:latest
```

Wayfinder is an intermediary registry/mirror, not a CRI interceptor, so the image
reference must name its host. Images requested from any other registry go
straight there.

### Agent HTTP API

| Method | Endpoint | Purpose |
| --- | --- | --- |
| `GET` | `/healthz` | Process liveness |
| `GET` | `/readyz` | Kubernetes access and local Node readiness |
| `GET` | `/telemetry` | Local node telemetry |
| `GET` | `/peers` | Current in-memory peer table |
| `GET`/`POST` | `/select-peer?image=...` | Score and select the best eligible peer |
| `GET` | `/images` | Verified content this node holds and can serve |
| `POST` | `/images` | Import an image into the local content store |
| `GET` | `/v2/...` | OCI distribution read API, with peer pull-through on a miss |
| `GET` | `/metrics` | Prometheus scrape endpoint |
| `GET` | `/api/v1/...` | Versioned aliases of the above |

The API has no authentication and no TLS. Keep it on a trusted local network.

---

## Dynamic experiment

Phase 4 asks whether Wayfinder changes its selected peer when conditions change,
using real HTTP transfers. The runner applies each condition to the peer that was
**actually selected** in the measured initial phase, then records the new scores,
the new selection, and the measured transfer.

```powershell
powershell -ExecutionPolicy Bypass -File scripts/run-dynamic-experiment.ps1 `
    -Image test-image-10mb.bin -Requests 3 -Concurrency 2 `
    -BandwidthBytesPerSecond 4194304 -DegradedLatency 150ms
```

```bash
bash scripts/run-dynamic-experiment.sh --image test-image-10mb.bin --requests 3 \
    --concurrency 2 --bandwidth-bytes-per-second 4194304 --degraded-latency 150ms
```

Scenarios: `initial`, `selected-peer-failure`, `latency-degradation`,
`high-packet-loss`, `bandwidth-degradation`, `high-cpu-load`, `recovery`, plus
two baseline phases for comparison. Every phase runs 7 or more phases
automatically; nothing requires manual intervention.

Outputs `results/dynamic-experiment.json`, `results/dynamic-experiment.csv`, and
charts in `results/plots/`. Methodology, the full measured table, and the
simulated-versus-measured breakdown are in
[docs/experiment.md](docs/experiment.md).

Regenerate charts:

```bash
python scripts/plot-experiment-results.py \
  --json results/dynamic-experiment.json --csv results/dynamic-experiment.csv \
  --outdir results/plots
```

---

## Benchmark

Phase 5 runs the same workload through both strategies across seven controlled
scenarios, changing only the selection strategy between modes.

```powershell
powershell -ExecutionPolicy Bypass -File scripts/run-benchmark.ps1 `
    -Image test-image-10mb.bin -Requests 20 -Concurrency 2 -DegradedBandwidth 4194304
```

```bash
bash scripts/run-benchmark.sh --image test-image-10mb.bin --requests 20 \
    --concurrency 2 --degraded-bandwidth 4194304
```

| Flag | Purpose |
| --- | --- |
| `--strategies` | Comma separated; default `baseline-first,wayfinder` |
| `--scenarios` | Comma separated; default all seven |
| `--requests` / `--concurrency` | Requests per strategy per scenario, and workers |
| `--degraded-peer` / `--overloaded-peer` / `--failure-peer` | Which peer each condition targets |
| `--degraded-latency` / `--degraded-bandwidth` / `--degraded-packet-loss` | Condition magnitudes |
| `--network-mode` | `simulated` (default) or `tc-netem`, which never auto-applies impairment |

Outputs `results/benchmark.json`, `results/benchmark.csv`, and six charts plus
`benchmark-summary.md` in `results/plots/`. Metric definitions, statistical
methodology, and interpretation are in [docs/benchmark.md](docs/benchmark.md).

Regenerate charts:

```bash
python scripts/plot-benchmark-results.py \
  --json results/benchmark.json --csv results/benchmark.csv --outdir results/plots
```

---

## Results

Only measured results appear here, taken from the generated result files. The
full tables and caveats are in [docs/experiment.md](docs/experiment.md) and
[docs/benchmark.md](docs/benchmark.md).

### Automatic peer-to-peer image distribution

Measured on a three-node Kind cluster (v1.37.0, containerd 2.3.4) with the
scripts in `scripts/`, reproduced by re-running them.

**A normal Kubernetes pull obtained 1,126,008 bytes from a peer.** Two nodes held
`prometheus/busybox:latest`; the third held nothing. A pod was applied with
`image: wayfinder.local:8080/prometheus/busybox:latest`. The requester reported
`image_source: wayfinder_peer`, `selected_peer: wayfinder-worker`, `attempts: 1`,
and the container started and exited 0.

```json
{"msg":"image served from wayfinder peer","image":"prometheus/busybox:latest",
 "image_source":"wayfinder_peer","selected_peer":"wayfinder-worker",
 "manifest_digest":"sha256:267c901b…","attempts":1,"bytes":1126008}
```

**A failing selected peer was recovered from.** The top-ranked peer was made
unreachable with an `iptables` reject on that node's port 8080 only, leaving that
node's kubelet and containerd healthy. The same pod then resolved with
`attempts: 2`, was served by the other peer, and the container started and
exited 0.

**An image no peer held fell back to the registry.** Requesting
`library/nginx:latest`, which no node held, produced
`image_source: upstream_registry` with the reason recorded, and the container
started and exited 0.

```json
{"msg":"image served from upstream registry after peer distribution failed",
 "image":"library/nginx:latest","image_source":"upstream_registry",
 "upstream":"http://host.docker.internal:5001","manifest_digest":"sha256:9c0f39aa…",
 "peer_failure_reason":"no peer advertises library/nginx:latest as verified Wayfinder content"}
```

These are single observations on one cluster, not a measured improvement over a
baseline; no claim of superiority is made. What they establish is that the
mechanism works and that the source of every image is attributable.

### Dynamic adaptation experiment

10 MiB image (SHA-256 `1d6ef77a...d07112`), 3 peers, 3 requests per phase,
concurrency 2, 150 ms injected latency, 15% simulated loss, 4 MiB/s rate limit.
27 requests, 27 attempts, 0 failures, 0 fallbacks, all checksums verified.

| Phase | peer-A score | Selected | peer-A measured RTT | Duration |
| --- | --- | --- | --- | --- |
| initial | 0.2361 | peer-A | 3.2 ms | 27-29 ms |
| selected-peer-failure | ineligible | peer-C | 3.2 ms | 28-35 ms |
| latency-degradation (+150 ms) | 0.9828 | peer-C | 152.6 ms | 27-38 ms |
| high-packet-loss (simulated) | 1.3581 | peer-C | 2.6 ms | 47-56 ms |
| bandwidth-degradation (4 MiB/s) | 0.2333 | peer-A | 2.7 ms | ~5.1 s |
| high-cpu-load (90% CPU) | 0.8137 | peer-C | 2.8 ms | 25-52 ms |
| recovery | 0.2317 | peer-A | 2.3 ms | 26-42 ms |

The clearest measured adaptation is latency: a 3.2 ms to 152.6 ms change in
measured round trip moved peer-A's score from 0.2361 to 0.9828 and selection to
peer-C. Recovery returned the score to 0.2317.

### Controlled benchmark

Same image, 3 peers, 20 requests per strategy per scenario, concurrency 2, 80 ms
injected latency, 10% simulated loss, 4 MiB/s rate limit. 280 requests, 280
successful, 0 failed, 0 fallbacks.

| Scenario | baseline-first avg | wayfinder avg | baseline p95 | wayfinder p95 |
| --- | --- | --- | --- | --- |
| equal-peers | **23.98 ms** | 27.93 ms | **45.67 ms** | 57.44 ms |
| latency-skew | 107.61 ms | **31.47 ms** | 129.50 ms | 48.29 ms |
| bandwidth-skew | 4962.84 ms | **662.05 ms** | 5212.36 ms | 5001.79 ms |
| overloaded-peer | 41.88 ms | **35.84 ms** | 60.98 ms | 63.27 ms |
| packet-loss (simulated) | **33.04 ms** | 35.19 ms | 71.81 ms | 49.23 ms |
| peer-failure | 40.19 ms | **37.94 ms** | 69.77 ms | 62.73 ms |
| recovery | **29.40 ms** | 32.50 ms | **43.86 ms** | 57.00 ms |

**Wayfinder's average was lower in 4 of 7 scenarios and higher in 3 of 7** on
this machine. In `latency-skew` and `bandwidth-skew` it moved decisively off the
degraded peer, and it was also marginally ahead in `overloaded-peer` and
`peer-failure`. It was behind in `equal-peers`, where nothing distinguishes the
peers, and in `packet-loss` and `recovery`. These are single-run observations
without confidence intervals, so the margins in `overloaded-peer`,
`peer-failure`, `packet-loss`, and `recovery` are not significant.

### An important measured finding

In both the experiment and the benchmark, **bandwidth degradation increased
transfer time sharply but did not change the selection score**: peer-A's score
moved only from 0.2361 to 0.2333 while its transfer time rose from about 27 ms to
about 5.1 s. Bandwidth is currently not a scoring factor, so the score could not
see it.

This is recorded as a **gap in the current factor set**, not as a conclusion
that bandwidth-aware scoring is required. Adding the factor needs its own
experiment showing the selection change *and* the benefit, without regressions
elsewhere. It is deliberately not added in this phase.

---

## Limitations

The full list is in [docs/limitations.md](docs/limitations.md). The most important:

- **Prototype.** No production readiness, authentication, or TLS.
- **Wayfinder is a mirror, not a CRI interceptor.** It does not watch the CRI or
  redirect other registries, so a workload must name its host for a pull to go
  through Wayfinder. The local HTTP transfer is not an OCI registry and does not
  transfer layers.
- **Loopback peers.** Experiment and benchmark peers are in-process HTTP servers on `127.0.0.1`, sharing one host, kernel, filesystem, and CPU set. No real NIC, no cross-node traffic.
- **Simulated packet loss by default.** `tc netem` is documented but never applied automatically. Where it was unavailable, the run records the condition as *not executed* rather than substituting a measurement.
- **Bandwidth is a server rate limit, not link capacity**, and throughput is not a telemetry field. **Bandwidth is not a scoring factor.**
- **The weights are experimental**, not calibrated, and results are only comparable within one scoring configuration. Normalization clamps, and there is no smoothing or hysteresis.
- **Benchmark results are environment-dependent** and reported as single-run observations with no confidence intervals.
- **Deployment validation covers Kind only.** The pull path was exercised on a real three-node Kind cluster, but admission webhooks, Pod Security Admission, and any non-containerd runtime remain unverified. See [docs/limitations.md](docs/limitations.md#11-live-deployment-status).
- **The race detector could not run** on the Windows C toolchain, so `-race` is unverified.
- **This project does not demonstrate superiority** over Dragonfly, Kraken, or any other image-distribution system, and it does not demonstrate that Wayfinder is faster in general.

---

## Future work

- **A containerd resolver plugin.** The pull path exists now; a plugin would remove
  the requirement for a workload to name Wayfinder's registry host, and allow
  transparent interception of any reference.
- **Real multi-node network experiments.** `tc netem` injection across real nodes, and a multi-node Kind cluster where peers are actual containers.
- **Bandwidth-aware scoring.** Add a measured throughput or rate-limit signal as a factor, and prove the benefit and the absence of regressions with a dedicated experiment before enabling it.
- **Larger-scale cluster testing.** Many peers, non-uniform topologies, concurrent multi-image pulls, and admission of churn during a pull.
- **Improved telemetry.** Real per-peer CPU and memory, measured packet loss, cache-hit probability, and a complete content inventory instead of `Node.Status.Images`.
- **Hysteresis and smoothing.** Score smoothing or stickiness to stop near-tied peers from flapping, which the benchmark currently shows.
- **More rigorous statistics.** Repeated trials, confidence intervals, and significance testing so small differences can be interpreted.
- **Comparison against real systems.** A fetch path now exists, so a comparison
  against Dragonfly or Kraken becomes meaningful; the current baseline is
  internal and weak.

---

## Project layout

```text
cmd/
  wayfinder/                    # Phase 1 simulator
  wayfinder-agent/              # Kubernetes agent binary
  wayfinder-image-server/       # standalone HTTP test-image peer
  wayfinder-transfer-benchmark/ # Phase 3 baseline vs adaptive benchmark
  wayfinder-dynamic-experiment/ # Phase 4 dynamic adaptation experiment
  wayfinder-benchmark/          # Phase 5 controlled scenario benchmark
internal/
  scoring/                      # the one selection algorithm
  models/                       # peers, telemetry, images, scores, transfers
  config/                       # scoring configuration and defaults
  simulation/                   # Phase 1 deterministic simulator
  k8s/                          # client-go client, node collector, pod discovery
  agent/                        # peer table, sync loop, HTTP API, OCI pull-through
  transfer/                     # HTTP server, client, executor, experiment layer
  oci/                          # content store, importer, registry, pull-through wire types
  observability/                # Prometheus text exposition
  metrics/                      # Phase 1 simulator counters
  bench/                        # Phase 5 scenario matrix
deploy/
  kubernetes/                   # Namespace, SA, RBAC, ConfigMap, DaemonSet, Service
  monitoring/                   # optional Grafana dashboard and metric docs
docs/                           # architecture, algorithm, containerd integration,
                                #   experiment, benchmark, limits
scripts/                        # image generation, experiment and benchmark runners,
                                #   manifest validation, tc/netem helper, Kind helpers,
                                #   containerd configuration and the pull demos
tests/                          # cross-package behaviour and metrics endpoint tests
results/                        # generated artifacts, not source
```
