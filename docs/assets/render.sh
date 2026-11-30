#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
HTML_FILE="$SCRIPT_DIR/architecture.html"

CHROME="${CHROME_BIN:-}"
if [[ -z "$CHROME" ]]; then
  for candidate in \
    "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" \
    "google-chrome" \
    "chromium" \
    "chromium-browser"; do
    if command -v "$candidate" >/dev/null 2>&1 || [[ -x "$candidate" ]]; then
      CHROME="$candidate"
      break
    fi
  done
fi

if [[ -z "$CHROME" ]]; then
  echo "error: Chrome/Chromium not found; set CHROME_BIN to render architecture PNGs" >&2
  exit 1
fi

render() {
  local lang="$1"
  local theme="$2"
  local out="$3"
  "$CHROME" \
    --headless=new \
    --disable-gpu \
    --hide-scrollbars \
    --force-device-scale-factor=2 \
    --window-size=1160,816 \
    --screenshot="$SCRIPT_DIR/$out" \
    "file://$HTML_FILE?lang=$lang&theme=$theme" >/dev/null 2>&1
  echo "rendered $out"
}

render en light architecture-light.png
render en dark  architecture-dark.png
render zh light architecture-zh-light.png
render zh dark  architecture-zh-dark.png
