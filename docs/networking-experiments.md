# Linux `tc`/`netem` transfer experiments

These commands are intentionally **not executed by the test, experiment, or
benchmark commands**. They change host networking and require Linux, root
privileges, and the `iproute2` package (`tc`).

The experiments use the local HTTP image server and the
`wayfinder-dynamic-experiment` and `wayfinder-benchmark` binaries. They do not
use containerd, CRI, or an OCI registry.

> **Current status:** no real `tc`/`netem` impairment was applied in the runs
> recorded in [experiment.md](experiment.md) and [benchmark.md](benchmark.md).
> The packet-loss scenario there used a clearly labelled **simulated** scorer
> input. Passing `-network-mode tc-netem` to either runner makes it record the
> packet-loss condition as *not executed* with an explicit reason, so a run can
> never silently claim a real network measurement it did not make.

## Safety rules

- Run commands only on a disposable VM, isolated network namespace, or a
  dedicated lab interface.
- Replace `eth0` with the actual interface.
- Review the dry-run output first.
- Do not run impairment commands on an interface carrying your SSH session.
- Always run the cleanup command when finished.

The helper script is dry-run by default:

```bash
bash scripts/tc-netem-experiment.sh --interface eth0 --mode latency --delay 50ms
```

It prints the command but does not execute it. To explicitly apply a change,
use `--apply`; the script additionally requires root and asks for confirmation.
`--yes` is available for controlled automation.

## Latency injection

Dry run:

```bash
bash scripts/tc-netem-experiment.sh \
  --interface eth0 --mode latency --delay 50ms
```

Explicit application:

```bash
sudo bash scripts/tc-netem-experiment.sh \
  --interface eth0 --mode latency --delay 50ms --apply
```

Equivalent direct command:

```bash
sudo tc qdisc replace dev eth0 root netem delay 50ms
```

## Bandwidth limitation

Dry run:

```bash
bash scripts/tc-netem-experiment.sh \
  --interface eth0 --mode bandwidth --rate 10mbit
```

Explicit application:

```bash
sudo bash scripts/tc-netem-experiment.sh \
  --interface eth0 --mode bandwidth --rate 10mbit --apply
```

Equivalent direct command:

```bash
sudo tc qdisc replace dev eth0 root netem rate 10mbit
```

## Packet loss

Dry run:

```bash
bash scripts/tc-netem-experiment.sh \
  --interface eth0 --mode loss --loss 2%
```

Explicit application:

```bash
sudo bash scripts/tc-netem-experiment.sh \
  --interface eth0 --mode loss --loss 2% --apply
```

Equivalent direct command:

```bash
sudo tc qdisc replace dev eth0 root netem loss 2%
```

## Remove the impairment

Dry run:

```bash
bash scripts/tc-netem-experiment.sh --interface eth0 --mode clean
```

Explicit cleanup:

```bash
sudo bash scripts/tc-netem-experiment.sh \
  --interface eth0 --mode clean --apply
```

Equivalent direct command:

```bash
sudo tc qdisc del dev eth0 root
```

If no qdisc exists, the cleanup helper treats that as already clean.

## Suggested experiment sequence

1. Generate a large local test file.
2. Start one or more `wayfinder-image-server` processes.
3. Run the benchmark without impairment and save the JSON/CSV results.
4. Apply one impairment mode at a time.
5. Repeat the same request count, worker count, file, and peer configuration.
6. Remove the impairment before changing modes.
7. Compare actual measured transfer duration, failures, bytes, and fallback
   counts. Do not infer a production performance claim from one run.
