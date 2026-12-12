# Wayfinder Selection Algorithm

This document specifies the selection algorithm exactly as implemented in
`internal/scoring/engine.go`. It is the single selection algorithm used by every
layer: the Phase 1 simulator, the Kubernetes agent, the Phase 4 dynamic
experiment, and the Phase 5 benchmark.

> **The weights in this algorithm are experimental.** They are configurable
> baseline values chosen to make the trade-offs legible, not values derived from
> measurement, literature, or production data. They have not been calibrated,
> cross-validated, or shown to be optimal. Changing them changes selection
> behaviour and invalidates comparisons across scoring configurations.

## 1. Inputs

The engine consumes `models.PeerSnapshot` values. Each snapshot carries:

| Field | Meaning | Source in the Kubernetes prototype | Source in the local experiment |
| --- | --- | --- | --- |
| `ID` | peer identity | node name | peer name |
| `Locality` | region, zone, rack | node labels | configured per peer |
| `Health` | `HEALTHY`, `DEGRADED`, `UNHEALTHY` | Node `Ready` and pressure conditions | server health state |
| `AvailableImages` | images the peer can serve | best-effort `Node.Status.Images` inventory | the served test image |
| `Telemetry.LatencyMs` | measured round trip | inter-agent HTTP RTT | HTTP `/healthz` probe |
| `Telemetry.CPUPercent` | host CPU | node-level `/proc` | configured experiment input |
| `Telemetry.MemoryPercent` | host memory | node-level `/proc` | configured experiment input |
| `Telemetry.PacketLossPercent` | packet loss | **not measured** | configured experiment input |
| `Telemetry.ActiveTransfers` | in-flight transfers | reported by the agent | measured from server stats |

Two fields exist in the model but are **not** scoring factors: bandwidth
(`BandwidthMbps`) and the health status is used only as a gate plus a flat
penalty. Bandwidth is deliberately excluded today; see
[limitations.md](limitations.md) and the measured evidence in
[experiment.md](experiment.md).

## 2. Eligibility gates

Gates run **before** scoring. A peer that fails a gate is marked ineligible with
a reason and its score is set to `math.MaxFloat64`, so it can never win.

1. **Image availability.** The peer must list the requested image. A peer
   without it is excluded with `image "<name>" not present on node`.
2. **Health.**
   - `UNHEALTHY` is excluded with `node health status is UNHEALTHY`.
   - `DEGRADED` stays **eligible** but receives a flat penalty, so it acts as a
     last resort rather than being removed.
   - `HEALTHY` is eligible with no penalty.
   - Any other value is excluded as an unknown status.

Ineligibility is always recorded, never silent: the reason is returned in the
`ScoreBreakdown`, exposed by the agent's `/select-peer` response, published in
the `wayfinder_peer_eligible` gauge, and written into every experiment and
benchmark result row.

## 3. Normalization

Heterogeneous units are mapped into `[0, 1]` so a weighted sum is meaningful.
All five factors are clamped to `[0, 1]`.

| Factor | Raw input | Reference | Normalized value |
| --- | --- | --- | --- |
| Latency | `latencyMs` | `normalization.max_reference_latency_ms` (default 200) | `min(1, latencyMs / ref)` |
| Load | `cpuPercent`, `memPercent` | 100 | `((cpu*0.5) + (mem*0.5)) / 100` |
| Active transfers | `transfers` | `normalization.max_reference_transfers` (default 10) | `min(1, transfers / ref)` |
| Packet loss | `lossPercent` | `normalization.max_reference_packet_loss_pct` (default 20) | `min(1, lossPercent / ref)` |
| Locality | topology distance | ordinal tier | see below |

Locality is derived from the client location, not measured:

| Relationship | Value |
| --- | --- |
| Same host or rack | 0.0 |
| Same zone | 0.2 |
| Same region | 0.6 |
| Different region | 1.0 |

Clamping has a real consequence: once latency reaches the reference value it
stops distinguishing between worse peers, and the same applies to loss and to
transfer concurrency. A peer at 400 ms latency and a peer at 2 s latency both
normalize to `1.0` and differ only through the other factors.

## 4. Scoring function

For an eligible peer `p`:

```text
score(p) = w.latency       * normLatency(p)
         + w.load          * normLoad(p)
         + w.transfers     * normTransfers(p)
         + w.packetLoss    * normPacketLoss(p)
         + w.locality      * normLocality(p)
         + healthPenalty(p)
```

`healthPenalty(p)` is `scoring.health_penalties.degraded_penalty` when the peer
is `DEGRADED` and `0` otherwise.

Default weights (`config.example.json`):

| Weight | Default | Rationale for the choice, not a validated result |
| --- | --- | --- |
| `latency` | 1.0 | Round-trip time is the most direct proxy for transfer cost. |
| `load` | 0.8 | A busy node slows hashing and I/O. |
| `transfers` | 1.2 | Queueing behind existing transfers is penalised slightly above plain latency. |
| `packetLoss` | 1.5 | Loss causes retransmission storms, so it is treated as the most severe factor. |
| `locality` | 0.5 | Topology still matters but less than measured conditions. |

**Lower is better.** A score of zero means an unloaded peer in the same rack
with no latency and no loss.

The score is an **estimated peer selection score**. It is deliberately *not* a
predicted transfer duration, a cost, or a throughput estimate. The experiment
and benchmark results show these are not the same thing: a rate-limited peer
can keep a low score while being many times slower to serve.

## 5. Selection process

1. Evaluate every candidate, producing a `ScoreBreakdown` for each.
2. Keep only eligible candidates.
3. Sort eligible candidates by ascending total score.
4. If no candidate is eligible, return an explicit **registry fallback** with the
   reason `no eligible peers available (missing image or unhealthy nodes)`.
5. If `scoring.fallback_threshold_score` is greater than zero and the best score
   exceeds it, return a registry fallback with the score and threshold in the
   reason. This bounds "the best available option is still bad".
6. Otherwise select the lowest-scoring peer and generate a reason by comparing
   the winner against the runner-up.

When several candidates are eligible, ties are broken by peer ID in
`internal/transfer` so a run is reproducible. The scoring engine itself returns
them in score order without a documented tie-break, which is a known
simplification.

### 5.1 Selection reason

The reason names the factors in which the winner beats the runner-up, for
example `lower estimated peer selection score (lower latency, lower host
load)`. This makes a decision explainable in the API response, in the logs, in
`/metrics`, and in every experiment record.

## 6. Fallback behaviour

There are two distinct fallback mechanisms, and they are easy to confuse:

| Mechanism | Trigger | Where it lives | What it means |
| --- | --- | --- | --- |
| **Registry fallback** | no eligible peer, or the best score exceeds the configured threshold | `scoring.Engine` | "Do not use a peer for this image; go upstream." |
| **Peer fallback** | the selected peer's HTTP transfer fails | `transfer.Executor` | "Try the next-best eligible peer before giving up." |

The registry fallback is a **selection** outcome and is counted by
`wayfinder_registry_fallbacks_total`. The peer fallback is a **transfer** outcome
and is counted by `wayfinder_transfer_fallbacks_total`. The executor always
attempts every ranked candidate in order, so a registry fallback after a failed
transfer is only reached when no eligible peer remains.

## 7. What is deliberately not in the algorithm

- **Bandwidth.** Not a factor. See the measured motivation in
  [experiment.md](experiment.md) and [benchmark.md](benchmark.md); the change is
  future work, not a present claim.
- **Layer or blob size.** Selection is per image reference. Layer-level
  scheduling, content hashing, and partial-resume logic are absent.
- **Cache-hit probability.** The image gate is binary, not probabilistic.
- **Peer trust, cost, or priority.** Not modelled.
- **History or hysteresis.** The score uses the current telemetry sample. There
  is no smoothing, so a single noisy RTT sample can change the winner. The
  benchmark results show this in practice, with selection occasionally split
  between two peers whose scores are nearly tied.

## 8. Configuration

Weights and normalization references are loaded from JSON
(`config.example.json` for the simulator and the Kubernetes ConfigMap, or
`-config` for the experiments). Changing the configuration changes the algorithm
behaviour, so results are only comparable within one configuration.
