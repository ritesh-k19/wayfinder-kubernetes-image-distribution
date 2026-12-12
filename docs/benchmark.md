# Phase 5: Controlled Benchmark

This document defines the benchmark and reports the run that was actually
executed. Every number in section 5 comes from `results/benchmark.json` and
`results/benchmark.csv`. If a scenario could not run, it is recorded as not
executed rather than filled in.

Related: [experiment.md](experiment.md) (dynamic adaptation study),
[algorithm.md](algorithm.md) (what the two strategies do differently),
[limitations.md](limitations.md).

## 1. What is compared

### A. Baseline

The existing baseline strategies in `internal/transfer`:

- `baseline-first`: always the first available peer, in peer-list order.
- `baseline-random`: a uniformly random available peer, using a seeded RNG so a
  run is reproducible.

Availability for a baseline means the peer is reachable and not unhealthy. No
telemetry is consulted.

### B. Wayfinder

The existing `internal/scoring` engine and `transfer.RankWayfinder`. The
executor ranks all eligible peers by the score documented in
[algorithm.md](algorithm.md) and tries them in ascending score order.

### What is held constant

The comparison is only the selection strategy. For every scenario and strategy
the runner uses the same peers, the same HTTP servers, the same image file and
checksum, the same scoring configuration, the same request count, and the same
concurrency. The runner never changes the scoring algorithm between modes, and
it does not reconfigure peers between strategies within a scenario. The
condition is applied once, both strategies are measured against it, and the
condition is restored afterwards.

## 2. Scenarios

Seven controlled scenarios run in this order:

| Scenario | Condition | How it is produced | Which peer |
| --- | --- | --- | --- |
| `equal-peers` | none | Every peer is identical: same latency, bandwidth, CPU, memory, packet loss, locality, capacity, health, and image availability | – |
| `latency-skew` | `application-level-controlled` | Server response delay added; resulting RTT measured by probe | degraded peer |
| `bandwidth-skew` | `application-level-controlled` | Server-side token-bucket rate limit | degraded peer |
| `overloaded-peer` | `application-level-controlled` | Reduced simultaneous-transfer capacity plus a high load input | overloaded peer |
| `packet-loss` | `simulated` | Loss value fed to the scorer only; **no packets are dropped** | degraded peer |
| `peer-failure` | `application-level-controlled` | Server switched to unhealthy; probes really return 503 | failed peer |
| `recovery` | `application-level-controlled` | Every peer restored to its baseline profile | – |

Every peer index defaults to **0**. That is deliberate: peer A has the lowest
baseline latency and load, so it is the peer both strategies would otherwise
prefer. Degrading a peer that already loses would make most scenarios a no-op.
The indexes are configurable with `-degraded-peer`, `-overloaded-peer`, and
`-failure-peer`.

### Peer baselines

The runner computes an explicit per-peer baseline for each scenario in
`runner.baselineFor`. The default baseline staggers latency per peer index
(2 ms, 8 ms, 14 ms with the shipped defaults) so most scenarios have a clear
best and worst peer.

`equal-peers` is the one scenario that overrides it: it uses a single
`BaselineLatency` for every peer and one shared rack, so all peers share an
identical locality. Every other scenario keeps the staggered profile, and
`recovery` returns to it. Tests assert both halves of that contract, so the
override cannot silently spread to another scenario.

The recorded peer profiles are written into `benchmark.json` for every scenario
under `scenarios[].peer_profiles`, so a result file can be audited without
rerunning the benchmark.

Condition provenance is written into the result files as `condition_kind` and
`condition_source`, per scenario, so a simulated value can never be read as an
environment measurement. `tc netem` is a distinct kind: passing
`-network-mode tc-netem` marks the `packet-loss` scenario **not executed** with
an explicit reason instead of applying host impairment.

## 3. Metrics

All metrics are computed from real `transfer.ExecutionRecord` values:

| Metric | Definition |
| --- | --- |
| `requests` | Requests issued for this strategy in this scenario |
| `successful_transfers` | Requests whose transfer completed with a verified checksum |
| `failed_transfers` | Requests with no successful attempt |
| `failed_attempts` | Individual HTTP attempts that failed; exceeds `failed_transfers` when a fallback succeeded |
| `total_attempts` | Individual HTTP attempts made |
| `fallback_count` | Requests that needed a second peer attempt |
| `registry_fallbacks` | Requests that fell back to the registry |
| `bytes_transferred` | Total bytes actually delivered and checksum-verified |
| `average_transfer_ms` | Mean end-to-end request duration |
| `median_transfer_ms` | 50th percentile of request durations |
| `p95_transfer_ms` | 95th percentile of request durations |
| `min_transfer_ms`, `max_transfer_ms` | Range of request durations |
| `average_attempt_ms` | Mean duration of a single HTTP attempt |
| `failure_rate` | `failed_transfers / requests` |
| `fallback_rate` | `fallback_count / requests` |
| `registry_fallback_rate` | `registry_fallbacks / requests` |
| `selected_peer_count` | Selections per peer |
| `selection_share` | Fraction of requests per peer |

Percentiles use the nearest-rank method on the sorted sample and return `0` for
an empty sample rather than a fabricated value. Rates are `0` when the
denominator is `0`.

### Statistical methodology and its limits

- The p95 is a **nearest-rank percentile of a single sample**, not a fitted
  distribution. With 20 requests it is effectively the slowest request.
- **No confidence intervals and no repeated trials** are performed. Differences
  of a few percent between strategies are within run-to-run variation.
- Request durations include connection setup and, for baseline strategies, any
  fallback waiting. `average_attempt_ms` is reported alongside so a
  fallback-heavy run can be inspected.
- **Comparisons are only valid** between runs with identical image, image size,
  request count, concurrency, peer count, scoring configuration, impairment
  profile, and environment. The report records all of these.

## 4. Outputs

```text
results/
    benchmark.json      nested: environment, config, scenarios, per-strategy metrics,
                       and a Prometheus snapshot per strategy
    benchmark.csv       one flattened row per measured request
    plots/
        benchmark-average-transfer-time.png
        benchmark-p95-transfer-time.png
        benchmark-failure-rate.png
        benchmark-fallback-rate.png
        benchmark-peer-distribution.png
        benchmark-transfer-durations.png
        benchmark-summary.md
```

The JSON records the environment block (OS, arch, Go version, CPU count,
hostname, network mode, loopback-only) because the numbers are
environment-dependent. The plotting script reads only these two files and
contains no benchmark constants; a chart with no data states that instead of
drawing values.

## 5. Recorded run

| Property | Value |
| --- | --- |
| Experiment ID | `benchmark-10mb` |
| Image | `test-image-10mb.bin`, 10,485,760 bytes |
| Image SHA-256 | `1d6ef77adcc0b3e9069ac3a1d9c77da4dc045537163f6f068636e11c80d07112` |
| Scoring configuration | `config.example.json` |
| Peers | 3 |
| Requests per strategy per scenario | 20 |
| Concurrency | 2 |
| Strategies | `baseline-first`, `wayfinder` |
| Scenarios executed | 7 of 7 |
| Total requests | 280 |
| Successful / failed | 280 / 0 |
| Fallbacks / registry fallbacks | 0 / 0 |
| Bytes transferred | 2,936,012,800 |
| Injected latency | 80 ms |
| Rate limit | 4 MiB/s |
| Simulated packet loss | 10% |
| Configured CPU during overload | 85% |
| Environment | `windows/amd64`, `go1.27.0`, loopback only |

### Measured results

| Scenario | Strategy | Avg ms | p95 ms | Failure | Fallback | Selected peers |
| --- | --- | --- | --- | --- | --- | --- |
| equal-peers | baseline-first | 23.98 | 45.67 | 0.0% | 0.0% | peer-A x20 |
| equal-peers | wayfinder | 27.93 | 57.44 | 0.0% | 0.0% | peer-A x1, peer-B x8, peer-C x11 |
| latency-skew | baseline-first | 107.61 | 129.50 | 0.0% | 0.0% | peer-A x20 |
| latency-skew | wayfinder | 31.47 | 48.29 | 0.0% | 0.0% | peer-B x12, peer-C x8 |
| bandwidth-skew | baseline-first | 4962.84 | 5212.36 | 0.0% | 0.0% | peer-A x20 |
| bandwidth-skew | wayfinder | 662.05 | 5001.79 | 0.0% | 0.0% | peer-A x3, peer-B x15, peer-C x2 |
| overloaded-peer | baseline-first | 41.88 | 60.98 | 0.0% | 0.0% | peer-A x20 |
| overloaded-peer | wayfinder | 35.84 | 63.27 | 0.0% | 0.0% | peer-B x14, peer-C x6 |
| packet-loss | baseline-first | 33.04 | 71.81 | 0.0% | 0.0% | peer-A x20 |
| packet-loss | wayfinder | 35.19 | 49.23 | 0.0% | 0.0% | peer-B x13, peer-C x7 |
| peer-failure | baseline-first | 40.19 | 69.77 | 0.0% | 0.0% | peer-B x20 |
| peer-failure | wayfinder | 37.94 | 62.73 | 0.0% | 0.0% | peer-B x14, peer-C x6 |
| recovery | baseline-first | 29.40 | 43.86 | 0.0% | 0.0% | peer-A x20 |
| recovery | wayfinder | 32.50 | 57.00 | 0.0% | 0.0% | peer-A x13, peer-B x7 |

The run summary records `scenarios_with_measured_differences: 7`, meaning at
least one reported metric differed between the two strategies in all seven
scenarios. That is an observation about the data, not a judgement.

### Recorded peer profiles

The `equal-peers` profiles recorded in `benchmark.json` are identical on every
field the scoring engine reads, which is the observable form of "genuinely
equal":

```text
peer-A: delay=2ms bw=0 cpu=15 mem=20 loss=0 cap=4 rack=peer healthy=True img=True
peer-B: delay=2ms bw=0 cpu=15 mem=20 loss=0 cap=4 rack=peer healthy=True img=True
peer-C: delay=2ms bw=0 cpu=15 mem=20 loss=0 cap=4 rack=peer healthy=True img=True
```

By contrast `latency-skew` and `recovery` keep the staggered default baseline
(2 ms, 8 ms, 14 ms), confirming the override is scoped to `equal-peers`:

```text
latency-skew: peer-A 82ms (2 + 80 injected), peer-B 8ms, peer-C 14ms
recovery:     peer-A 2ms,  peer-B 8ms,  peer-C 14ms
```

## 6. Interpreting the results

**Wayfinder's average was lower in four scenarios.** `latency-skew` dropped from
107.61 ms to 31.47 ms (about 3.4x) and `bandwidth-skew` from 4962.84 ms to
662.05 ms (about 7.5x); both are cases where the adaptive strategy moved off the
degraded peer, which is what the scoring function is designed to do. Note that
the bandwidth benefit is **indirect**: it came from the active-transfer term
reacting to peer-A's own queued throttled transfers, not from any bandwidth
measurement, since bandwidth is not a scoring factor. `overloaded-peer` (41.88 ms
to 35.84 ms) and `peer-failure` (40.19 ms to 37.94 ms) also favoured the adaptive
strategy, but by margins of roughly 15% and 6% that are within the run-to-run
variation of this setup and should not be treated as real.

**Wayfinder's average was higher in three scenarios.** `equal-peers` (23.98 ms to
27.93 ms), `packet-loss` (33.04 ms to 35.19 ms), and `recovery` (29.40 ms to
32.50 ms).

- In `equal-peers` all peers are identical, so the scorer has nothing to
  exploit. It selected peer-C 11 times, peer-B 8 times, and peer-A once, purely
  from sampling noise in the measured RTT, and that spread across three equally
  good peers is the visible cost. The p95 gap (57.44 ms against 45.67 ms) shows
  the same effect. With a 14% mean difference on identical peers, this scenario
  is measuring the **absence of hysteresis and the noise in the latency
  measurement**, not a real difference in peer quality.
- In `packet-loss` the loss was **simulated**. The adaptive strategy reacted to a
  scorer input and moved off a peer that was in fact serving fine, which is the
  clearest cost of a simulated factor driving selection.
- In `recovery` every peer is back to baseline, so this repeats the
  `equal-peers` situation: the spread is measurement noise, not a real
  difference.

**No transfers failed anywhere.** With 3 healthy peers and a failed peer simply
excluded, the executor's alternate-attempt path and the registry fallback were
never needed in this run. Those paths are covered by unit tests instead, and the
zero failure and fallback rates above should be read as "the conditions did not
trigger them", not as evidence that they are unreachable.

### What these results do not establish

- They do not show Wayfinder is faster in general. Its average was lower in 4 of
  7 scenarios and higher in 3 of 7 on this machine, and the scenarios where it
  lost include the one where the peers are identical by construction.
- They do not compare against Dragonfly, Kraken, or any other image-distribution
  system. Only the two selection strategies implemented in this repository are
  compared.
- They do not measure real network conditions, real container image pulls, or
  multi-node Kubernetes clusters.
- The differences are single-run observations without confidence intervals. The
  equal-peers tie and the recovery gap are both small enough to be run-to-run
  variation.

## 7. Reproducing it

```powershell
powershell -ExecutionPolicy Bypass -File scripts/run-benchmark.ps1 `
    -Image test-image-10mb.bin -Requests 20 -Concurrency 2 `
    -DegradedBandwidth 4194304 -DegradedLatency 80ms -ExperimentId benchmark-10mb
```

```bash
bash scripts/run-benchmark.sh --image test-image-10mb.bin --requests 20 \
    --concurrency 2 --degraded-bandwidth 4194304 --degraded-latency 80ms \
    --experiment-id benchmark-10mb
```

The runner verifies prerequisites, verifies or generates the image, builds the
binary, runs every scenario for every strategy, verifies the result files,
generates the charts, and removes its temporary build directory. Regenerate the
charts alone with:

```bash
python scripts/plot-benchmark-results.py \
    --json results/benchmark.json --csv results/benchmark.csv --outdir results/plots
```

Useful variations:

```bash
# Include the random baseline as a third strategy
bash scripts/run-benchmark.sh --strategies baseline-first,baseline-random,wayfinder

# A single scenario, for quick iteration
bash scripts/run-benchmark.sh --scenarios latency-skew

# Four peers
bash scripts/run-benchmark.sh --peers 4
```
