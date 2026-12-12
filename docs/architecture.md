# Wayfinder Architecture

> Migrated from the repository root to `docs/architecture.md` and updated for the
> transfer, experiment, benchmark, and observability layers. This is the single
> architecture reference; other documents link here rather than repeating it.

Related documents: [algorithm.md](algorithm.md) (the scoring function),
[containerd-integration.md](containerd-integration.md) (how a normal Kubernetes
image pull reaches Wayfinder),
[experiment.md](experiment.md) (the dynamic adaptation study),
[benchmark.md](benchmark.md) (the controlled baseline comparison),
[limitations.md](limitations.md), and
[networking-experiments.md](networking-experiments.md) (`tc`/`netem` safety).

## 1. Overview and research goal

**Wayfinder** investigates whether adaptive peer selection can improve
container image distribution in Kubernetes clusters under dynamically changing
peer and network conditions.

In Kubernetes clusters, nodes frequently pull large container layers. P2P image
distribution systems such as Dragonfly and Kraken already reduce upstream
registry bandwidth. Wayfinder does not compete with them: it studies the
*narrower* question of which **peer** to fetch from, given measured peer
conditions, and it produces the experiments used to evaluate that decision.

## 2. Architectural layers

Wayfinder is built as five layers that can be used independently. Only the
Kubernetes boundary uses a third-party dependency (`client-go`); everything else
is the Go standard library, including the Prometheus exposition format.

```text
+---------------------------------------------------------------------+
|  L5  experiment / benchmark drivers (cmd/, internal/bench)          |
|      dynamic adaptation study, controlled scenario matrix            |
+---------------------------------------------------------------------+
|  L4  observability (internal/observability)                         |
|      Prometheus text exposition, shared by L1-L3                    |
+---------------------------------------------------------------------+
|  L3  transfer experiment layer (internal/transfer)                  |
|      HTTP image server, downloader, executor, metrics, reports      |
+---------------------------------------------------------------------+
|  L2  Kubernetes prototype (internal/agent, internal/k8s)            |
|      DaemonSet agent, discovery, peer table, HTTP API               |
+---------------------------------------------------------------------+
|  L1  scoring engine (internal/scoring, internal/models)             |
|      the single selection algorithm, shared by every layer          |
+---------------------------------------------------------------------+
```

The dependency direction is strictly downward. `internal/scoring` never imports a
higher layer, which is what allows the simulator, the Kubernetes agent, the
dynamic experiment, and the benchmark to produce identical selection decisions
for identical inputs.

### 2.1 Component responsibilities

1. **`internal/models`** — the shared data vocabulary.
   - `Peer`: a cluster node hosting cached image content, with locality and health.
   - `Telemetry`: a point-in-time sample of latency, CPU, memory, packet loss, and active transfers.
   - `ContainerImage`: an image reference and its size.
   - `ScoreBreakdown`: normalized factors, weighted contributions, the total score, eligibility, and a human-readable reason. This is what makes a decision auditable.

2. **`internal/config`** — loads the scoring configuration and its defaults. Weights are treated as **configurable experimental values**, not established constants.

3. **`internal/scoring`** — the single selection algorithm. Eligibility gates, telemetry normalization, the weighted lower-is-better sum, the lowest-score choice, and the registry-fallback rule. See [algorithm.md](algorithm.md).

4. **`internal/simulation`** (Phase 1) — deterministic cluster state and synthetic transfer modelling. Durations printed here are **simulated** and are not benchmark results.

5. **`internal/k8s`** — the `client-go` boundary. Node collection from the Kubernetes API, node-level CPU and memory sampling from a read-only host `/proc` mount, and Pod-based peer discovery.

6. **`internal/agent`** — the DaemonSet runtime. An in-memory peer table, a polling sync loop, a readiness model, and the HTTP API: `/healthz`, `/readyz`, `/telemetry`, `/peers`, `/select-peer`, `/metrics`.

7. **`internal/transfer`** — a real HTTP image-transfer experiment. A local test file is served over HTTP and downloaded with SHA-256 verification, a simultaneous-transfer capacity gate, a token-bucket rate limit, and a configurable artificial response delay. It is **not** an OCI registry, not a CRI hook, and not a containerd integration.

8. **`internal/observability`** — a dependency-free Prometheus registry. Counters, gauges, and histograms rendered in the text exposition format, with low-cardinality labels only. Shared by the agent, the experiment, and the benchmark so one scrape covers all layers. See `deploy/monitoring/README.md`.

9. **`internal/bench`** — the controlled scenario matrix. It reuses `internal/transfer` and `internal/scoring` unchanged and varies only the selection strategy between compared modes.

10. **`internal/metrics`** — the Phase 1 simulator's aggregate counters, kept separate from the Prometheus layer because it reports synthetic values.

## 3. Scoring methodology

The full model — normalization table, weighted sum, health penalty, and
fallback rule — is in [algorithm.md](algorithm.md). In architecture terms:

```text
eligibility gates -> normalize telemetry -> weighted lower-is-better sum -> lowest score wins
                                                                            |
                                            no eligible peer --------------+--> registry fallback
```

The result is strictly an **estimated peer selection score**. It is not a
predicted transfer time, not a cost, and not a throughput estimate.

## 4. Data flows

### 4.1 Kubernetes request flow

1. Kubernetes schedules the `DaemonSet` pod and injects the node name, pod name, namespace, and Pod IP through the downward API.
2. The agent builds a `client-go` client from its in-cluster service account and validates Node and Pod access before becoming ready.
3. The collector reads its Node object. `Ready` and pressure conditions become the peer's health state; labels provide locality.
4. The collector samples host CPU and memory from the read-only `/proc` mount and serves the result at `/telemetry`.
5. Discovery lists running pods labelled `app=wayfinder` and `app.kubernetes.io/component=agent`, removes the local pod and node, and registers the remaining remote agents in the in-memory peer table. The serving node is intentionally not a candidate in this remote-peer prototype.
6. Every sync interval the agent requests each peer's `/telemetry` over the Pod network, measures the HTTP round trip, validates the responding node identity and snapshot freshness, and updates the peer table. Stale scrapes and non-ready pods are excluded.
7. A selection request converts peer entries into `models.PeerSnapshot` values. `internal/scoring` applies its gates, normalizes the factors, and picks the lowest score. Selection is strict by default; `permissive:true` is an explicit prototype convenience while kubelet image inventory warms up.
8. The response contains the selected peer, the full score breakdown, and a reason. If no peer is eligible, the result is an explicit registry fallback.
9. The same pass updates the Prometheus gauges so `/metrics` reflects the live decision.

No step in this flow performs an image pull or a layer transfer. Steps 1-9 are
the **advisory** path: a client asks which peer to use and the agent answers.

### 4.2 Container image pull flow

There is a second path, in which the agent acts on its own selection. It is
triggered by containerd, not by a client:

```text
kubelet -> CRI PullImage -> containerd
        -> GET /v2/<repo>/manifests/<ref> on the node's own Wayfinder agent
             |  hit  -> serve from the verified content store
             |  miss -> pullThroughHandler.obtain(reference)
                          |
                          +-> PeersWithContentImage: only peers that advertised
                          |   the reference as verified content
                          +-> scoring.Engine.SelectBestPeer  (unchanged)
                          +-> ImagePuller, candidates in ascending score order,
                          |   each import pinned to the peer's manifest digest,
                          |   manifest/config/layers SHA-256 verified
                          +-> no candidate succeeded -> import from the
                              configured upstream registry
             v
        containerd pulls, verifies, unpacks, starts the container
```

Only manifest reads are intercepted; blob reads stream straight through. The
handler is `internal/agent/pullthrough.go`, it wraps the same
`internal/oci/registry` handler the agent already served, and it delegates the
entire decision to `ImagePuller` and `scoring.Engine`. Every log line carries an
`image_source` of `local_content`, `wayfinder_peer` or `upstream_registry`, and a
reason. containerd is configured with a `certs.d` mirror host; full detail,
including the rejected CRI-plugin and redirect alternatives, is in
[containerd-integration.md](containerd-integration.md).

### 4.3 Experiment and benchmark flow

```text
local test image file
        |
        v
transfer.Server (one per peer, 127.0.0.1:0)
        |  GET /image    real body transfer, SHA-256 verified
        |  GET /healthz  RTT probe used as the latency input
        v
transfer.Downloader -> transfer.Executor -> scoring.Engine
        |
        +--> ExecutionRecord (attempts, durations, bytes, status, checksum)
                  |
                  +--> results/*.json and results/*.csv
                  +--> Prometheus counters, gauges, histograms
                  +--> charts generated from the result files
```

The scenario drivers in `internal/bench` and the dynamic runner in
`internal/transfer` mutate only the *conditions* around the peers: health,
response delay, rate limit, simultaneous-transfer capacity, and the scorer's
load and loss inputs. They never alter the selection algorithm.

## 5. Metric provenance and fidelity

The project keeps four concepts strictly separate. Every experiment result file
labels which one produced each number, using per-field `*_source` values for
telemetry and a `condition_kind` per scenario.

| Concept | Where it appears | Fidelity |
| --- | --- | --- |
| Peer selection score | scoring engine output, `/metrics`, all result files | Algorithmic, unitless, lower is better |
| Simulated transfer duration | `internal/simulation` output | **Synthetic.** Never evidence of performance |
| Measured transfer duration | `internal/transfer`, `/metrics`, benchmark and experiment results | Real HTTP body transfer with checksum verification, under a local rate limit or a simulated condition |
| Environment measurement | host `/proc`, Kubernetes Node conditions, inter-agent RTT | Real, but not NIC-level and not from a container runtime |

## 6. Kubernetes runtime details

```text
Kubernetes API (Nodes + Pods)
          |
          v
  DaemonSet agent on every node
          |
          +--> NodeCollector --> /telemetry
          |
          +--> DiscoveryService --> in-memory PeerTable
          |                              |
          |                              v
          +----------------------> existing scoring.Engine
                                         |
                                         v
                              /select-peer HTTP response
                              /metrics Prometheus scrape
```

- `deploy/kubernetes/daemonset.yaml` uses the downward API for pod identity and a read-only host `/proc` mount for resource samples.
- `internal/k8s/discovery.go` lists `app=wayfinder` pods and filters the local node and non-running pods.
- `internal/agent/syncer.go` polls each peer's `/telemetry`, measures inter-agent RTT, and validates identity and freshness.
- `internal/agent/server.go` exposes the HTTP API and emits JSON structured logs.
- `rbac.yaml` grants only namespaced `pods:list` and cluster-scoped `nodes:get`. There is no cluster-admin binding.
- The Service is headless so each agent keeps a stable Pod IP identity. The DaemonSet tolerates Kind's control-plane taint so the default local cluster runs one agent per node.

The manifests are validated statically by `scripts/validate-manifests.*`, which
reports exactly which checks ran. See [limitations.md](limitations.md) for the
current deployment-validation status.

This control-plane path is advisory. It does not intercept image pulls, implement
containerd or CRI hooks, or transfer OCI layers. Those boundaries are
intentional. The separate pull-through path in section 4.2 is the one that acts on
a selection, and it acts by serving a cache miss rather than by intercepting
anything.

## 7. Extension points

- **A containerd resolver or CRI plugin** would make the mirror host unnecessary
  and remove the requirement for a workload to name Wayfinder's registry. It
  would consume the existing `scoring.Engine` output as a resolver decision; no
  scoring change is required. The reasons it was not used are recorded in
  [containerd-integration.md](containerd-integration.md).
- **Parallel candidate racing**, instead of trying candidates in ascending score
  order, would cut the latency penalty of an unresponsive first choice. The
  pull-through handler's in-flight de-duplication is already the shape such a
  change would take.
- **Bandwidth as a scoring factor** requires one more normalization term and
  weight. The measured evidence motivating it is recorded in
  [experiment.md](experiment.md) and [benchmark.md](benchmark.md); the change
  itself is deliberately not made in this phase.
- **Real `tc`/`netem` injection** is documented in
  [networking-experiments.md](networking-experiments.md) and is never applied
  automatically.
- **Telemetry sources** can be replaced behind `internal/k8s` without touching
  the scorer, because the scorer only consumes `models.PeerSnapshot`.
