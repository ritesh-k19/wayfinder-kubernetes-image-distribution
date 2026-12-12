#!/usr/bin/env bash
set -euo pipefail

MODE="latency"
INTERFACE=""
DELAY="50ms"
RATE="10mbit"
LOSS="5%"
APPLY=false
ASSUME_YES=false

usage() {
  cat <<'EOF'
Usage:
  tc-netem-experiment.sh --interface eth0 [--mode latency|bandwidth|loss|clean] [options]
  tc-netem-experiment.sh --interface eth0 --mode clean --apply --yes

Default behavior is dry-run only. Network changes require --apply, root, and
an interactive confirmation (or --yes).
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --interface) INTERFACE="${2:-}"; shift 2 ;;
    --mode) MODE="${2:-}"; shift 2 ;;
    --delay) DELAY="${2:-}"; shift 2 ;;
    --rate) RATE="${2:-}"; shift 2 ;;
    --loss) LOSS="${2:-}"; shift 2 ;;
    --apply) APPLY=true; shift ;;
    --yes) ASSUME_YES=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if [[ -z "$INTERFACE" ]]; then
  echo "--interface is required" >&2
  usage >&2
  exit 2
fi
case "$MODE" in
  latency) TC_ARGS=(qdisc replace dev "$INTERFACE" root netem delay "$DELAY") ;;
  bandwidth) TC_ARGS=(qdisc replace dev "$INTERFACE" root netem rate "$RATE") ;;
  loss) TC_ARGS=(qdisc replace dev "$INTERFACE" root netem loss "$LOSS") ;;
  clean) TC_ARGS=(qdisc del dev "$INTERFACE" root) ;;
  *) echo "mode must be latency, bandwidth, loss, or clean" >&2; exit 2 ;;
esac

if [[ "$APPLY" == false ]]; then
  echo "DRY RUN only. Execute explicitly with --apply after reviewing:"
  printf 'sudo tc'; printf ' %q' "${TC_ARGS[@]}"; printf '\n'
  exit 0
fi

if [[ "$(id -u)" -ne 0 ]]; then
  echo "--apply requires root; run the printed command with sudo or use a root shell" >&2
  exit 1
fi
command -v tc >/dev/null 2>&1 || {
  echo "tc is required (install iproute2)" >&2
  exit 1
}
if [[ "$ASSUME_YES" == false ]]; then
  read -r -p "Apply this network change to ${INTERFACE}? [y/N] " answer
  [[ "$answer" == "y" || "$answer" == "Y" ]] || {
    echo "cancelled"
    exit 0
  }
fi
# The clean command is intentionally allowed to report that no qdisc exists.
if [[ "$MODE" == "clean" ]]; then
  tc qdisc del dev "$INTERFACE" root 2>/dev/null || true
else
  tc "${TC_ARGS[@]}"
fi
echo "Applied ${MODE} experiment on ${INTERFACE}."
