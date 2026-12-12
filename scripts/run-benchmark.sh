#!/usr/bin/env bash
# Reproducible runner for the Wayfinder Phase 5 controlled benchmark.
#
# Steps, with no manual intervention:
#   1. verify prerequisites
#   2. verify or generate the test image
#   3. build the benchmark binary
#   4. initialize peers and run every scenario for every strategy
#   5. verify the machine-readable results
#   6. generate the comparison charts from those results
#   7. clean up temporary build state
#
# Host networking is never modified. The packet-loss scenario uses a clearly
# labeled simulated scorer input. Real tc/netem injection stays a separate,
# explicit operation (see docs/networking-experiments.md).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$REPO_ROOT"

IMAGE_PATH="test-image.bin"
IMAGE_SIZE_MB=10
PEERS=3
REQUESTS=20
CONCURRENCY=2
STRATEGIES="baseline-first,wayfinder"
SCENARIOS=""
SETTLE_DELAY="150ms"
SEED=1
DEGRADED_LATENCY="80ms"
DEGRADED_BANDWIDTH=524288
DEGRADED_PACKET_LOSS=10
DEGRADED_PEER=0
OVERLOADED_PEER=0
FAILURE_PEER=0
NETWORK_MODE="simulated"
CONFIG_PATH="config.example.json"
EXPERIMENT_ID="benchmark-local"
OUTPUT_DIR="results"
PLOT_DIR="results/plots"
REGENERATE_IMAGE=false
KEEP_BINARY=false
PYTHON_BIN="${PYTHON_BIN:-}"

# Auto-detect an interpreter that can import matplotlib. PYTHON_BIN overrides.
detect_python() {
  local candidate
  for candidate in python3 python py; do
    if command -v "$candidate" >/dev/null 2>&1; then
      if "$candidate" - <<'PY' >/dev/null 2>&1
import importlib.util, sys
sys.exit(0 if importlib.util.find_spec("matplotlib") else 1)
PY
      then
        echo "$candidate"
        return 0
      fi
    fi
  done
  return 1
}

usage() {
  cat <<'EOF'
Usage: run-benchmark.sh [options]

  --image PATH                     test image (default: test-image.bin)
  --image-size-mb N                size used when the image is generated (default: 10)
  --regenerate-image               recreate the image even if it exists
  --peers N                        number of peers (default: 3)
  --requests N                     measured requests per strategy per scenario (default: 20)
  --concurrency N                  concurrent workers (default: 2)
  --strategies LIST                comma separated (default: baseline-first,wayfinder)
  --scenarios LIST                 comma separated; default is every documented scenario
  --settle-delay DUR               pause after establishing or restoring a condition
  --seed N                         seed used by baseline-random
  --degraded-latency DUR           added response delay (default: 80ms)
  --degraded-bandwidth N           rate limit in bytes per second (default: 524288)
  --degraded-packet-loss N         simulated packet-loss scorer input (default: 10)
  --degraded-peer N                zero-based degraded peer index (default: 0)
  --overloaded-peer N              zero-based overloaded peer index (default: 0)
  --failure-peer N                 zero-based failed peer index (default: 0)
  --network-mode MODE              simulated (default) or tc-netem
  --config PATH                    scoring configuration (default: config.example.json)
  --experiment-id ID               identifier stored in every result row
  --output-dir DIR                 results directory (default: results)
  --plot-dir DIR                   chart directory (default: results/plots)
  --keep-binary                    do not delete the temporary built binary
  -h, --help                       show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --image) IMAGE_PATH="$2"; shift 2 ;;
    --image-size-mb) IMAGE_SIZE_MB="$2"; shift 2 ;;
    --regenerate-image) REGENERATE_IMAGE=true; shift ;;
    --peers) PEERS="$2"; shift 2 ;;
    --requests) REQUESTS="$2"; shift 2 ;;
    --concurrency) CONCURRENCY="$2"; shift 2 ;;
    --strategies) STRATEGIES="$2"; shift 2 ;;
    --scenarios) SCENARIOS="$2"; shift 2 ;;
    --settle-delay) SETTLE_DELAY="$2"; shift 2 ;;
    --seed) SEED="$2"; shift 2 ;;
    --degraded-latency) DEGRADED_LATENCY="$2"; shift 2 ;;
    --degraded-bandwidth) DEGRADED_BANDWIDTH="$2"; shift 2 ;;
    --degraded-packet-loss) DEGRADED_PACKET_LOSS="$2"; shift 2 ;;
    --degraded-peer) DEGRADED_PEER="$2"; shift 2 ;;
    --overloaded-peer) OVERLOADED_PEER="$2"; shift 2 ;;
    --failure-peer) FAILURE_PEER="$2"; shift 2 ;;
    --network-mode) NETWORK_MODE="$2"; shift 2 ;;
    --config) CONFIG_PATH="$2"; shift 2 ;;
    --experiment-id) EXPERIMENT_ID="$2"; shift 2 ;;
    --output-dir) OUTPUT_DIR="$2"; shift 2 ;;
    --plot-dir) PLOT_DIR="$2"; shift 2 ;;
    --keep-binary) KEEP_BINARY=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

case "$NETWORK_MODE" in
  simulated|tc-netem) ;;
  *) echo "--network-mode must be simulated or tc-netem" >&2; exit 2 ;;
esac

log() { printf '\n=== %s ===\n' "$1"; }

# 1. Prerequisites.
log "1/7 verifying prerequisites"
command -v go >/dev/null 2>&1 || { echo "go is required" >&2; exit 1; }
echo "go: $(go version)"
if [[ -z "$PYTHON_BIN" ]]; then
  if ! PYTHON_BIN="$(detect_python)"; then
    echo "a python interpreter with matplotlib is required for chart generation" >&2
    echo "install it with: python -m pip install matplotlib" >&2
    exit 1
  fi
fi
echo "python: $("$PYTHON_BIN" --version 2>&1)"
if [[ "$NETWORK_MODE" == "tc-netem" ]]; then
  echo "note: --network-mode tc-netem never applies host impairment automatically."
fi

# 2. Test image.
log "2/7 verifying test image"
if [[ "$REGENERATE_IMAGE" == true ]]; then
  rm -f "$IMAGE_PATH"
fi
if [[ ! -f "$IMAGE_PATH" ]]; then
  echo "generating ${IMAGE_SIZE_MB} MiB test image at ${IMAGE_PATH}"
  bash "$SCRIPT_DIR/generate-test-image.sh" "$IMAGE_PATH" "$IMAGE_SIZE_MB"
else
  echo "reusing existing image: $IMAGE_PATH"
fi
[[ -s "$IMAGE_PATH" ]] || { echo "test image is empty: $IMAGE_PATH" >&2; exit 1; }
echo "sha256: $(sha256sum "$IMAGE_PATH" | awk '{print $1}')"
echo "bytes:  $(wc -c < "$IMAGE_PATH" | tr -d ' ')"

# 3. Build.
log "3/7 building the benchmark binary"
BIN_DIR="$(mktemp -d)"
BINARY="$BIN_DIR/wayfinder-benchmark"
cleanup() {
  if [[ "$KEEP_BINARY" == true ]]; then
    echo "keeping binary: $BINARY"
  else
    rm -rf "$BIN_DIR"
  fi
}
trap cleanup EXIT
go build -o "$BINARY" ./cmd/wayfinder-benchmark

# 4. Run every scenario for every strategy.
log "4/7 running the controlled benchmark"
mkdir -p "$OUTPUT_DIR"
ARGS=(
  -experiment-id "$EXPERIMENT_ID"
  -image "$IMAGE_PATH"
  -config "$CONFIG_PATH"
  -peers "$PEERS"
  -requests "$REQUESTS"
  -concurrency "$CONCURRENCY"
  -strategies "$STRATEGIES"
  -settle-delay "$SETTLE_DELAY"
  -seed "$SEED"
  -degraded-latency "$DEGRADED_LATENCY"
  -degraded-bandwidth-bytes-per-second "$DEGRADED_BANDWIDTH"
  -degraded-packet-loss-percent "$DEGRADED_PACKET_LOSS"
  -degraded-peer "$DEGRADED_PEER"
  -overloaded-peer "$OVERLOADED_PEER"
  -failure-peer "$FAILURE_PEER"
  -network-mode "$NETWORK_MODE"
  -json "$OUTPUT_DIR/benchmark.json"
  -csv "$OUTPUT_DIR/benchmark.csv"
)
if [[ -n "$SCENARIOS" ]]; then
  ARGS+=(-scenarios "$SCENARIOS")
fi
"$BINARY" "${ARGS[@]}"

# 5. Verify the artifacts.
log "5/7 verifying machine-readable results"
JSON_PATH="$OUTPUT_DIR/benchmark.json"
CSV_PATH="$OUTPUT_DIR/benchmark.csv"
[[ -s "$JSON_PATH" ]] || { echo "missing JSON results: $JSON_PATH" >&2; exit 1; }
[[ -s "$CSV_PATH" ]]  || { echo "missing CSV results: $CSV_PATH" >&2; exit 1; }
"$PYTHON_BIN" - "$JSON_PATH" "$CSV_PATH" <<'PY'
import csv, json, sys
json_path, csv_path = sys.argv[1], sys.argv[2]
with open(json_path, encoding="utf-8") as handle:
    report = json.load(handle)
with open(csv_path, encoding="utf-8", newline="") as handle:
    rows = list(csv.DictReader(handle))
scenarios = report.get("scenarios") or []
executed = [s for s in scenarios if s.get("executed")]
skipped = [s for s in scenarios if not s.get("executed")]
assert executed, "no scenario was executed"
assert rows, "CSV report contains no decision rows"
print(f"experiment_id : {report['experiment_id']}")
print(f"image_bytes   : {report['image_size_bytes']}")
print(f"image_sha256  : {report['image_sha256']}")
print(f"rows          : {len(rows)}")
print(f"scenarios run : {len(executed)}")
for scenario in executed:
    for entry in scenario.get("strategies") or []:
        print(
            "  {name:<18} {strategy:<15} avg={avg:9.2f}ms p95={p95:9.2f}ms "
            "fail={fail:.1f}% fb={fb:.1f}%".format(
                name=scenario["name"],
                strategy=entry["strategy"],
                avg=entry.get("average_transfer_ms", 0.0),
                p95=entry.get("p95_transfer_ms", 0.0),
                fail=100.0 * float(entry.get("failure_rate", 0.0)),
                fb=100.0 * float(entry.get("fallback_rate", 0.0)),
            )
        )
for scenario in skipped:
    print(f"  {scenario['name']:<18} NOT EXECUTED: {scenario.get('skip_reason', '')}")
PY

# 6. Charts from the generated results.
log "6/7 generating charts from the generated results"
"$PYTHON_BIN" "$SCRIPT_DIR/plot-benchmark-results.py" \
  --json "$JSON_PATH" \
  --csv "$CSV_PATH" \
  --outdir "$PLOT_DIR"

# 7. Cleanup is handled by the EXIT trap.
log "7/7 done"
echo "JSON results : $JSON_PATH"
echo "CSV results  : $CSV_PATH"
echo "charts       : $PLOT_DIR"
echo
echo "Interpretation: read docs/benchmark.md and $PLOT_DIR/benchmark-summary.md."
echo "Benchmark numbers are only comparable between runs with identical"
echo "parameters and an identical environment block in the report."
