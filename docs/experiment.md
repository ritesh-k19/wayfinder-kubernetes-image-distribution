# Phase 4: Dynamic Adaptation Experiment

This document records the dynamic adaptation study: what was run, how, and what
was actually measured. Every number below comes from a generated result file.
Nothing here is estimated or illustrative.

The research question the experiment exists to inform:

> Under changing peer network and node conditions, does Wayfinder adapt its peer
> selection based on measured telemetry?

The experiment is designed to **produce evidence**, not to answer that question.
The answer depends on the run, and the interesting cases are the ones where
selection did *not* change.

## 1. Method

The runner starts real HTTP peers on loopback, establishes a starting condition,
then for each phase: re-probes peer telemetry, performs real transfers, records
the exact selection decision together with the measured transfer, applies the
next condition, and finally restores it.

```text
initial telemetry -> initial scores -> initial selection -> transfer
      -> condition change -> new telemetry -> new scores
      -> new selection -> transfer -> ... -> recovery
```

Peer profiles follow the requested example: peer A low latency and low load,
peer B medium latency and medium load, peer C high latency and low load. Every
condition is applied to the peer that was **actually selected in the measured
initial phase**, so the result is attributable.

Nine phases run in order: `initial` (Wayfinder), `initial-baseline-first`,
`initial-baseline-random`, `selected-peer-failure`, `latency-degradation`,
`high-packet-loss`, `bandwidth-degradation`, `high-cpu-load`, `recovery`.

## 2. Simulated versus measured conditions

This distinction is stored in the result files, not only in this document. Each
scenario has a `condition_type`, and each telemetry field carries a `*_source`.

| Scenario | `condition_type` | How the condition was produced |
| --- | --- | --- |
| initial | `initial` | Configured profiles; RTT measured by a real HTTP `/healthz` probe |
| selected peer failure | `measured_http_failure` | Peer's HTTP server switched to unhealthy; probes really return 503 |
| latency degradation | `server_response_delay` | Artificial server response delay, then **measured** with an RTT probe |
| high packet loss | `simulated_scorer_input` | **Simulated.** A loss value is fed to the scorer only. No packets are dropped |
| bandwidth degradation | `server_rate_limiter` | **Real.** The server enforces a byte-rate limit and the transfer is really slowed |
| high CPU load | `local_cpu_burner_plus_simulated_input` | Real CPU burners run in the runner process; the scorer's CPU input is configured, not sampled per peer |
| recovery | `restored_condition` | Conditions restored, then RTT and transfers measured again |

Telemetry provenance values in the result files:

| Field | `*_source` |
| --- | --- |
| latency | `measured_http_health_probe` |
| CPU, memory | `configured_experiment_input` |
| packet loss | `simulated_experiment_input` |
| active transfers | `measured_server_stats` |
| bandwidth | `configured_server_rate_limit` |

**Real `tc netem` injection was not executed.** Passing
`-network-mode tc-netem` makes the runner record the packet-loss condition as
*not executed* with an explicit note. It never applies host impairment
automatically. See [networking-experiments.md](networking-experiments.md) for the
explicit, reviewed path.

## 3. Recorded run

| Property | Value |
| --- | --- |
| Experiment ID | `dynamic-10mb` |
| Image | `test-image-10mb.bin` |
| Image size | 10,485,760 bytes |
| Image SHA-256 | `1d6ef77adcc0b3e9069ac3a1d9c77da4dc045537163f6f068636e11c80d07112` |
| Peers | 3 |
| Requests per scenario | 3 |
| Concurrency | 2 |
| Injected latency | 150 ms |
| Simulated packet loss | 15% |
| Rate limit | 4 MiB/s |
| Configured CPU during load | 90% |
| Local CPU burners | 2 |
| `scenario-duration` / `telemetry-interval` | 200 ms / 100 ms |
| Scoring configuration | `config.example.json` |
| Scenarios executed | 7 of 7 condition phases |
| Transfers | 27 requests, 27 attempts |
| Failures / fallbacks / registry fallbacks | 0 / 0 / 0 |
| Result files | `results/dynamic-experiment.json`, `results/dynamic-experiment.csv` |

Peer-A was the peer selected in the measured initial phase, so it received
every condition. Scores are the existing engine's lower-is-better totals.

| Phase | peer-A | peer-B | peer-C | Selected | peer-A measured RTT | Transfer duration |
| --- | --- | --- | --- | --- | --- | --- |
| initial | 0.2361 | 0.5559 | 0.3178 | peer-A x2, peer-C x1 | 3.2 ms | 27-29 ms |
| selected-peer-failure | ineligible | 0.5532 | 0.3131 | peer-C x3 | 3.2 ms | 28-35 ms |
| latency-degradation (+150 ms) | 0.9828 | 0.5527 | 0.3126 | peer-C x3 | 152.6 ms | 27-38 ms |
| high-packet-loss (simulated 15%) | 1.3581 | 0.5533 | 0.3135 | peer-C x3 | 2.6 ms | 47-56 ms |
| bandwidth-degradation (4 MiB/s) | 0.2333 | 0.5515 | 0.3122 | peer-A x2, peer-C x1 | 2.7 ms | ~5.06-5.11 s, 56 ms |
| high-cpu-load (90% CPU) | 0.8137 | 0.5510 | 0.3113 | peer-C x3 | 2.8 ms | 25-52 ms |
| recovery | 0.2317 | 0.5518 | 0.3131 | peer-A x2, peer-C x1 | 2.3 ms | 26-42 ms |

Every one of the 27 transfers delivered all 10,485,760 bytes with a matching
SHA-256 checksum.

## 4. Measured observations

1. **Selection changed in every condition except bandwidth.** The initially
   selected peer became ineligible under failure and was not retried first.
2. **The latency condition produced the clearest measured adaptation.** peer-A's
   probed round trip rose from 3.2 ms to 152.6 ms, its score rose from 0.2361 to
   0.9828, and selection moved to peer-C. The score change is directly
   attributable to a measured RTT change.
3. **The simulated packet-loss input and the configured CPU input also changed
   selection**, raising peer-A's score to 1.3581 and 0.8137 respectively. These
   are scorer inputs, so the selection change is real but the underlying
   condition is not a measured network or host property.
4. **Bandwidth degradation increased transfer time but did not change
   selection.** peer-A's score was essentially unchanged, 0.2361 to 0.2333,
   because bandwidth is not a scoring factor, while the measured transfer
   duration rose from about 27 ms to about 5.1 s. This is the clearest recorded
   example of the selection score failing to predict transfer cost.

   This observation is **evidence, not a conclusion**. It shows that the current
   factor set does not capture bandwidth. It does not establish that
   bandwidth-aware selection is required, would help, or would be safe to
   enable. That would need a separate experiment that adds the factor, shows the
   selection change, and then shows the transfer-time benefit without
   regressions elsewhere. The factor is deliberately not added in this phase.
5. **Recovery returned the score to baseline** (0.2317 against 0.2361
   initially) and selection returned to peer-A.
6. **Occasional peer-C decisions inside an otherwise peer-A phase are explained
   by a measured input.** During the bandwidth phase peer-A still had one
   transfer in flight from its own throttled request, which raised its score by
   0.12 through the active-transfer factor and made peer-C the lower score at that
   instant. This is the concurrency term working as designed, not noise, though
   it also shows the absence of any hysteresis.
7. **Reaction time was about 332 ms from condition application to the first
   recorded decision** in every phase. That is dominated by the deliberate
   `scenario-duration` and `telemetry-interval` settle windows, so it is not a
   detection-latency measurement.

## 5. Environment

| Property | Value |
| --- | --- |
| OS / arch | `windows` / `amd64` |
| Go | `go1.27.0` |
| Peers | in-process HTTP servers on `127.0.0.1` |
| Network | loopback only, no real NIC, no cross-node traffic |
| Image | random bytes, not a container image |
| `tc`/`netem` | not used |

Because every peer is a loopback HTTP server in one process, the durations
measure the HTTP transfer path plus the local rate limiter, not real network
behaviour. The scenario matrix in [benchmark.md](benchmark.md) inherits the same
caveat.

## 6. Reproducing it

```powershell
powershell -ExecutionPolicy Bypass -File scripts/run-dynamic-experiment.ps1 `
    -Image test-image-10mb.bin -Requests 3 -Concurrency 2 `
    -BandwidthBytesPerSecond 4194304 -DegradedLatency 150ms -ExperimentId dynamic-10mb
```

```bash
bash scripts/run-dynamic-experiment.sh --image test-image-10mb.bin --requests 3 \
    --concurrency 2 --bandwidth-bytes-per-second 4194304 --degraded-latency 150ms \
    --experiment-id dynamic-10mb
```

Then regenerate the charts:

```bash
python scripts/plot-experiment-results.py \
    --json results/dynamic-experiment.json \
    --csv results/dynamic-experiment.csv \
    --outdir results/plots
```

Charts produced from the measured files: transfer time comparison, peer
selection over time, peer score over time, failures and fallbacks, and a
`summary.md` describing the conditions. A chart whose data is empty says so
rather than drawing values.

## 7. What this experiment does not show

- No container image pull, no OCI layer transfer, no containerd or CRI involvement.
- No real packet loss, no real multi-node network, no real bandwidth limit.
- No statistical treatment: a handful of requests per phase, no confidence
  intervals, no repeated trials. The comparison in
  [benchmark.md](benchmark.md) uses more requests but the same limits.
- No proof that adaptive selection is better in production. It shows what the
  prototype does under controlled conditions.
- No superiority over any existing image-distribution system.
