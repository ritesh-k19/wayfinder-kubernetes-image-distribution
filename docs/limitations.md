# Limitations

This document states what Wayfinder is not, so nothing in the repository is
over-interpreted. It is deliberately blunt.

## 1. This is a prototype

Wayfinder is a research and placement-quality project. It is not a
production-ready component. The code is small enough to read end to end, the
defaults favour clarity over performance, and several deliberate simplifications
are listed below.

## 2. It is a mirror, not a containerd interceptor

Wayfinder does **not** intercept Kubernetes image pulls. There is no containerd
resolver, CRI shim, or `imagefs` integration, and it does not watch the CRI. A
workload must name Wayfinder's registry host in its image reference to be routed
through it; any other registry is contacted directly, exactly as before.

What it does do is participate in the pull through containerd's own documented
mirror mechanism: each node's agent serves its verified content store over the OCI
distribution API, containerd is pointed at it with a `certs.d` host, and on a
manifest miss the agent obtains the image from a peer itself. containerd performs
an ordinary pull and does not know Wayfinder is involved. Details and the
alternatives that were rejected are in
[containerd-integration.md](containerd-integration.md).

The consequences that matter:

- A workload image reference must change, for example
  `wayfinder.local:8080/library/nginx:latest`.
- Each node serves only its own store, so first use on a node is a network
  transfer. There is no cross-node prefetch or cache warming.
- The agent's OCI endpoint is read-only, unauthenticated and, on each node, bound
  to loopback.
- Only single-platform manifests are supported; a multi-platform index is
  reported as unsupported rather than resolved to a platform manifest.
- The importer speaks plain HTTP, so an upstream registry that requires a token
  challenge cannot be used for seeding or fallback.

The local HTTP image transfer in `internal/transfer` is still **not** an
image-distribution system. It serves a local test file over `GET /image` with a
SHA-256 header. It is not an OCI registry, does not implement a registry API, does
not speak any P2P protocol, and does not transfer OCI layers or blobs. It is the
experiment harness and is unrelated to the OCI path.

## 3. Kubernetes selection is advisory

- Selection is strict by default on image availability. `permissive:true` exists
  as an explicit prototype convenience while kubelet's `Node.Status.Images`
  inventory lags; it is not a production recommendation.
- The serving node is intentionally not a candidate in the remote-peer
  prototype, so a two-node cluster has a single remote candidate.
- The agent API has **no authentication and no TLS**. It must stay on a trusted
  local prototype network.
- Readiness depends on `WAYFINDER_REQUIRE_KUBERNETES=true` plus a successful
  local Node read, but that is a startup contract, not a hardened runtime.

## 4. Network experiments depend on the test environment

- **Packet loss is simulated by default.** A loss value is fed to the scorer and
  no packets are dropped. Real `tc netem` injection is documented but is
  **never applied automatically**; it requires an explicit reviewed command,
  root, and confirmation. Where it was unavailable, the run records the
  condition as *not executed* rather than substituting a measurement.
- **Bandwidth is a server-side rate limit**, not link capacity, and throughput is
  not measured as a telemetry field. Only the resulting transfer duration is
  measured.
- **Latency is an artificial server response delay**, then measured with a real
  HTTP probe. That is not the same as network latency, and it excludes DNS,
  TCP handshake variation, retransmission, and switch behaviour.
- **CPU load** is a configured scorer input. Real burner goroutines run during
  the overload scenarios, but they execute in the runner process and the
  telemetry records the value as configured, not sampled per peer.

## 5. Peers run on loopback in the local experiment

Every peer in the dynamic experiment and the benchmark is an in-process HTTP
server bound to `127.0.0.1`. Consequences:

- There is no real NIC, no cross-node traffic, and no inter-host latency.
- All peers share one host kernel, one filesystem, and one CPU set, so
  "different peers" do not mean different machines.
- The test image is random bytes, not a container image, so there is no
  decompression, layer assembly, or content-addressed verification.
- Results therefore characterise the HTTP transfer path plus the local rate
  limiter. They do not characterise a Kubernetes cluster.

## 6. Benchmark results are environment-dependent

- The numbers in [benchmark.md](benchmark.md) come from one machine, one image,
  one request count, and one concurrency setting. A different machine will
  produce different numbers.
- The p95 is a nearest-rank percentile of a small sample, effectively the
  slowest request. **No confidence intervals and no repeated trials** are
  computed, so small differences are not significant.
- Only two strategies implemented in this repository are compared. Baseline
  selection is a weak reference point, not a state-of-the-art system.

## 7. Bandwidth is not a scoring factor

Bandwidth is currently absent from the scoring function, even though the
recorded experiment shows a rate-limited peer keeping a low score while being
roughly 180 times slower to serve. That is recorded as a measurement of a
**gap in the current factor set**. It is not evidence that bandwidth-aware
scoring would help, that it would be safe to enable, or that it should be added
without further experiments. See [experiment.md](experiment.md) and
[benchmark.md](benchmark.md).

## 8. The weights are experimental

The weights in [algorithm.md](algorithm.md) are configurable baseline values
chosen to make trade-offs legible. They are **not** derived from measurement,
literature, or production data, and they have not been calibrated or
cross-validated. Results are only comparable within one scoring configuration.

The scoring function also has known simplifications:

- No smoothing or hysteresis, so one noisy sample can change the winner. The
  benchmark shows selection splitting between two near-tied peers.
- Normalization clamps at the reference value, so beyond the reference (for
  example 200 ms latency) peers stop being distinguished on that factor.
- Selection is per image reference, with a binary cache-hit gate. There is no
  layer-level scheduling, no partial resume, and no cache-hit probability.
- Peer trust, priority, and cost are not modelled.
- An undocumented tie-break exists in the engine; `internal/transfer` breaks
  ties by peer ID for reproducibility.

## 9. Telemetry is a local approximation

- Host CPU and memory come from node-level `/proc`, not cAdvisor, eBPF, or a
  metrics pipeline.
- Kind nodes share the host kernel, so `/proc` samples are not node-isolated.
- Packet loss is not measured at all.
- `Node.Status.Images` is not a complete cache inventory, which is the reason
  the strict image gate can produce a registry fallback while a node is in fact
  warming up.
- Inter-agent RTT is measured through the agent HTTP API, so it includes agent
  processing time, not just network time.

## 10. Prometheus integration is deliberately minimal

The metrics endpoint in `internal/observability` implements counters, gauges, and
histograms in the Prometheus text exposition format using only the standard
library, to avoid adding a large dependency tree. The consequences:

- It is not a full client: there are no exemplars, native histograms, or
  OpenMetrics negotiation.
- The Grafana dashboard is **optional**. Nothing in the build, test, or run path
  depends on Prometheus or Grafana.
- Transfer metrics are only populated by processes that actually transfer
  images. A cluster that only performs advisory selection shows empty transfer
  panels, which is expected.

## 11. Live deployment status

`scripts/validate-manifests.*` performs YAML parsing, structural assertions
about labels, selectors, RBAC, probes, security context, ConfigMap, Service, and
DaemonSet, and a `kubectl create --dry-run=client --validate=false` decode. That
is a static check and is not a deployment on its own.

Separately, the DaemonSet has since been deployed and exercised on a real
three-node Kind cluster (Kubernetes v1.37.0, containerd 2.3.4), which covers
cross-node peer discovery, the readiness path against a real API server, and real
image pulls. What was actually observed is recorded in
[containerd-integration.md](containerd-integration.md).

Still unverified, on any cluster:

- Admission webhooks and Pod Security Admission policy.
- Behaviour under API-server defaulting that differs from the manifests as
  written.
- Any non-Kind runtime. The integration is expressed in containerd
  configuration, so a Docker or CRI-O runtime would need its own equivalent and is
  not covered.
- Multi-node clusters with heterogeneous networks, real WAN latency, or a large
  number of peers.

Note that on Kind every node shares one Docker/WSL2 host, so per-node CPU load
cannot be isolated. Per-node network delay can be, with `tc netem`, which is what
makes it the better fault to inject when studying selection.

## 12. Tooling limits recorded in this environment

- `go test -race ./...` is blocked by the Windows C toolchain
  (`cc1.exe: sorry, unimplemented: 64-bit mode not compiled in`), and
  `CGO_ENABLED=0 go test -race` correctly refuses because `-race` requires cgo.
  The race detector has therefore **not** been run on this platform. The
  concurrent paths are covered by `internal/observability` concurrency tests and
  by design review, not by the race detector.
- The Bash runners were verified with `bash -n` and by inspection; the available
  `bash` had no Go toolchain, so only the PowerShell runners were executed end to
  end.

## 13. What this project does not demonstrate

- It does **not** demonstrate that Wayfinder is faster than
  `baseline-first` or `baseline-random`. On the recorded run it was faster in 2
  of 7 scenarios and slower in 4 of 7.
- It does **not** demonstrate superiority over existing image-distribution
  systems such as Dragonfly, Kraken, or containerd's own content store. Those
  systems solve a different and larger problem, and no comparison was run.
- It does **not** demonstrate production readiness, cluster-scale behaviour, or
  correctness under real image pulls.
