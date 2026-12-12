#!/usr/bin/env bash
set -euo pipefail

OUTPUT="${1:-test-image.bin}"
SIZE_MB="${2:-256}"

case "$SIZE_MB" in
  ''|*[!0-9]*)
    echo "size must be a positive integer number of MiB" >&2
    exit 2
    ;;
esac
if [[ "$SIZE_MB" -le 0 ]]; then
  echo "size must be greater than zero" >&2
  exit 2
fi

mkdir -p "$(dirname "$OUTPUT")"
echo "Generating ${SIZE_MB} MiB test image at ${OUTPUT}..."
dd if=/dev/urandom of="$OUTPUT" bs=1M count="$SIZE_MB" status=progress
sha256sum "$OUTPUT"
ls -lh "$OUTPUT"
