#!/usr/bin/env bash
# Reproducible runner for the Wayfinder Phase 4 dynamic adaptation experiment.
#
# The runner performs every step without manual intervention:
#   1. verify prerequisites
#   2. verify or generate the test image
#   3. build the experiment binary
#   4. run all scenarios with real HTTP transfers
#   5. verify the machine-readable results
#   6. generate the charts from those results
#   7. clean up temporary experiment state
#
# Default behavior is safe: it never touches host networking. The packet-loss
# scenario uses a clearly labeled simulated scorer input. Real tc/netem
# injection is a separate, explicit operation (see docs/networking-experiments.md).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$REPO_ROOT"

IMAGE_PATH="test-image.bin"
IMAGE_SIZE_MB=10
PEERS=3
REQUESTS=3
CONCURRENCY=2
TELEMETRY_INTERVAL="100ms"
SCENARIO_DURATION="200ms"
CPU_LOAD_WORKERS=2
PACKET_LOSS_PERCENT=15
BANDWIDTH_BYTES_PER_SECOND=2097152
DEGRADED_LATENCY="150ms"
INITIAL_LATENCY_BASE="2ms"
INITIAL_LATENCY_STEP="8ms"
DEGRADED_CPU_PERCENT=90
DEGRADED_MEMORY_PERCENT=85
NETWORK_MODE="simulated"
CONFIG_PATH="config.example.json"
EXPERIMENT_ID="dynamic-local"
SEED=1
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
Usage: run-dynamic-experiment.sh [options]

  --image PATH                 test image (default: test-image.bin)
  --image-size-mb N            generate the image when missing (default: 10)
  --regenerate-image           recreate the image even if it exists
  --peers N                    number of peers, 3 or 4 (default: 3)
  --requests N                 measured transfers per scenario (default: 3)
  --concurrency N              concurrent workers per scenario (default: 2)
  --telemetry-interval DUR     telemetry settle pause (default: 100ms)
  --scenario-duration DUR      pause after a condition is applied (default: 200ms)
  --cpu-load-workers N         local CPU burner goroutines (default: 2)
  --packet-loss-percent N      simulated packet-loss scorer input (default: 15)
  --bandwidth-bytes-per-second N  degraded peer rate limit (default: 2097152)
  --degraded-latency DUR        added server response delay (default: 150ms)
  --initial-latency-base DUR   peer A server delay (default: 2ms)
  --initial-latency-step DUR   added delay per peer index (default: 8ms)
  --degraded-cpu-percent N     degraded peer CPU input (default: 90)
  --degraded-memory-percent N  degraded peer memory input (default: 85)
  --network-mode MODE          simulated (default) or tc-netem
  --config PATH                scoring configuration (default: config.example.json)
  --experiment-id ID           identifier stored in every result row
  --seed N                     seed for baseline-random selection
  --output-dir DIR             results directory (default: results)
  --plot-dir DIR               chart directory (default: results/plots)
  --keep-binary                do not delete the temporary built binary
  -h, --help                   show this help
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
    --telemetry-interval) TELEMETRY_INTERVAL="$2"; shift 2 ;;
    --scenario-duration) SCENARIO_DURATION="$2"; shift 2 ;;
    --cpu-load-workers) CPU_LOAD_WORKERS="$2"; shift 2 ;;
    --packet-loss-percent) PACKET_LOSS_PERCENT="$2"; shift 2 ;;
    --bandwidth-bytes-per-second) BANDWIDTH_BYTES_PER_SECOND="$2"; shift 2 ;;
    --degraded-latency) DEGRADED_LATENCY="$2"; shift 2 ;;
    --initial-latency-base) INITIAL_LATENCY_BASE="$2"; shift 2 ;;
    --initial-latency-step) INITIAL_LATENCY_STEP="$2"; shift 2 ;;
    --degraded-cpu-percent) DEGRADED_CPU_PERCENT="$2"; shift 2 ;;
    --degraded-memory-percent) DEGRADED_MEMORY_PERCENT="$2"; shift 2 ;;
    --network-mode) NETWORK_MODE="$2"; shift 2 ;;
    --config) CONFIG_PATH="$2"; shift 2 ;;
    --experiment-id) EXPERIMENT_ID="$2"; shift 2 ;;
    --seed) SEED="$2"; shift 2 ;;
    --output-dir) OUTPUT_DIR="$2"; shift 2 ;;
    --plot-dir) PLOT_DIR="$2"; shift 2 ;;
    --keep-binary) KEEP_BINARY=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if [[ "$NETWORK_MODE" != "simulated" && "$NETWORK_MODE" != "tc-netem" ]]; then
  echo "--network-mode must be simulated or tc-netem" >&2
  exit 2
fi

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
log "3/7 building the experiment binary"
BIN_DIR="$(mktemp -d)"
BINARY="$BIN_DIR/wayfinder-dynamic-experiment"
cleanup() {
  if [[ "$KEEP_BINARY" == true ]]; then
    echo "keeping binary: $BINARY"
  else
    rm -rf "$BIN_DIR"
  fi
}
trap cleanup EXIT
go build -o "$BINARY" ./cmd/wayfinder-dynamic-experiment

# 4. Run every scenario.
log "4/7 running the dynamic adaptation experiment"
mkdir -p "$OUTPUT_DIR"
"$BINARY" \
  -experiment-id "$EXPERIMENT_ID" \
  -image "$IMAGE_PATH" \
  -config "$CONFIG_PATH" \
  -peers "$PEERS" \
  -requests "$REQUESTS" \
  -concurrency "$CONCURRENCY" \
  -telemetry-interval "$TELEMETRY_INTERVAL" \
  -scenario-duration "$SCENARIO_DURATION" \
  -cpu-load-workers "$CPU_LOAD_WORKERS" \
  -packet-loss-percent "$PACKET_LOSS_PERCENT" \
  -bandwidth-bytes-per-second "$BANDWIDTH_BYTES_PER_SECOND" \
  -degraded-latency "$DEGRADED_LATENCY" \
  -initial-latency-base "$INITIAL_LATENCY_BASE" \
  -initial-latency-step "$INITIAL_LATENCY_STEP" \
  -degraded-cpu-percent "$DEGRADED_CPU_PERCENT" \
  -degraded-memory-percent "$DEGRADED_MEMORY_PERCENT" \
  -network-mode "$NETWORK_MODE" \
  -seed "$SEED" \
  -json "$OUTPUT_DIR/dynamic-experiment.json" \
  -csv "$OUTPUT_DIR/dynamic-experiment.csv"

# 5. Verify the artifacts.
log "5/7 verifying machine-readable results"
JSON_PATH="$OUTPUT_DIR/dynamic-experiment.json"
CSV_PATH="$OUTPUT_DIR/dynamic-experiment.csv"
[[ -s "$JSON_PATH" ]] || { echo "missing JSON results: $JSON_PATH" >&2; exit 1; }
[[ -s "$CSV_PATH" ]]  || { echo "missing CSV results: $CSV_PATH" >&2; exit 1; }
"$PYTHON_BIN" - "$JSON_PATH" "$CSV_PATH" <<'PY'
import csv, json, sys
json_path, csv_path = sys.argv[1], sys.argv[2]
with open(json_path, encoding="utf-8") as handle:
    report = json.load(handle)
with open(csv_path, encoding="utf-8", newline="") as handle:
    rows = list(csv.DictReader(handle))
assert report["records"], "JSON report contains no decision records"
assert rows, "CSV report contains no decision rows"
assert len(rows) == len(report["records"]), "row count mismatch between JSON and CSV"
scenarios = sorted({r["scenario"] for r in rows})
print(f"experiment_id : {report['experiment_id']}")
print(f"image_bytes   : {report['image_size_bytes']}")
print(f"image_sha256  : {report['image_sha256']}")
print(f"decisions     : {len(rows)}")
print(f"scenarios     : {', '.join(scenarios)}")
for condition in report.get("conditions", []):
    state = "executed" if condition.get("executed") else "not-executed"
    print(f"condition     : {condition.get('name')} [{condition.get('type')}] {state}")
PY

# 6. Charts from the generated results.
log "6/7 generating charts from the generated results"
"$PYTHON_BIN" "$SCRIPT_DIR/plot-experiment-results.py" \
  --json "$JSON_PATH" \
  --csv "$CSV_PATH" \
  --outdir "$PLOT_DIR"

# 7. Cleanup is handled by the EXIT trap.
log "7/7 done"
echo "JSON results : $JSON_PATH"
echo "CSV results  : $CSV_PATH"
echo "charts       : $PLOT_DIR"
echo
echo "Interpretation: read $PLOT_DIR/summary.md and the README section"
echo "'Phase 4: dynamic adaptation experiment' before drawing conclusions."
