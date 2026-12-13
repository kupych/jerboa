#!/usr/bin/env bash
# Install Jerboa's automatic 360° camera plug-in ingest on Linux (no root needed).
# Uses a systemd --user .path watcher on /run/media/$USER and /media/$USER so
# plugging in an Insta360 X5 (U-Disk mode) or its microSD card automatically:
#   1. Copies new takes locally (and notifies you when it's safe to unplug)
#   2. Stitches to 360° equirectangular with orbis-reframe (reframe_export)
#   3. Transcodes a 2-tier adaptive fMP4 HLS ladder (H.264 2.8K + H.265 5.7K)
#   4. Uploads straight to Jerboa's S3 bucket and marks the video ready

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"

BIN_SRC="${1:-${REPO_DIR}/bin/jerboa-sync-linux-amd64}"
BIN_DST="${HOME}/.local/bin/jerboa-sync"
UNIT_DIR="${HOME}/.config/systemd/user"

if [[ ! -x "$BIN_SRC" ]]; then
    echo "Building jerboa-sync-linux-amd64..."
    make -C "$REPO_DIR" build-sync
fi

mkdir -p "${HOME}/.local/bin" "$UNIT_DIR"
install -m 0755 "$BIN_SRC" "$BIN_DST"
install -m 0644 "${SCRIPT_DIR}/jerboa-video-ingest.service" "${UNIT_DIR}/jerboa-video-ingest.service"
install -m 0644 "${SCRIPT_DIR}/jerboa-video-watch.path" "${UNIT_DIR}/jerboa-video-watch.path"

systemctl --user daemon-reload
systemctl --user enable --now jerboa-video-watch.path

echo ""
echo "Installed:"
echo "  binary : $BIN_DST"
echo "  units  : $UNIT_DIR/jerboa-video-{watch.path,ingest.service}"
echo ""
echo "Current video pipeline config:"
"$BIN_DST" video config
echo ""
echo "Check logs anytime with:"
echo "  journalctl --user -u jerboa-video-ingest.service -f"
