#!/usr/bin/env bash
set -euo pipefail

# Standalone cohere-hc uninstaller.
# Removes ONLY cohere-hc binary, Herdr symlinks, and user service definitions.
# Preserves state database by default (pass --purge-state to delete it).

PREFIX="${COHERE_HC_BIN_DIR:-$HOME/.local/bin}"
HERDR_CFG="${HERDR_APP_CONFIG_DIR:-$HOME/.config/herdr-app}"
STATE_DIR="${COHERE_HC_STATE_DIR:-$HOME/.local/state/cohere-hc}"
PURGE_STATE=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --bin-dir) PREFIX="$2"; shift 2 ;;
    --state-dir) STATE_DIR="$2"; shift 2 ;;
    --purge-state) PURGE_STATE=1; shift ;;
    -h|--help)
      echo "Usage: $0 [--bin-dir DIR] [--state-dir DIR] [--purge-state]"
      exit 0
      ;;
    *) echo "Unknown flag: $1" >&2; exit 2 ;;
  esac
done

rm -f "$PREFIX/cohere-hc"
rm -f "$HERDR_CFG/mods/cohere-hc"
rm -f "$HERDR_CFG/layouts/cohere-hc.json"
rm -f "$HOME/.config/systemd/user/cohere-hc-coord.service"
rm -f "$HOME/.config/systemd/user/cohere-hc-witness.service"
rm -f "$HOME/.config/systemd/user/cohere-hc-worker.service"
rm -f "$HOME/Library/LaunchAgents/dev.cohere.hc.coord.plist"
rm -f "$HOME/Library/LaunchAgents/dev.cohere.hc.witness.plist"
rm -f "$HOME/Library/LaunchAgents/dev.cohere.hc.worker.plist"

if [[ "$PURGE_STATE" -eq 1 ]]; then
  rm -rf "$STATE_DIR"
  echo "Removed cohere-hc state directory: $STATE_DIR"
else
  echo "Preserved state directory: $STATE_DIR (use --purge-state to remove)"
fi

echo "Uninstalled cohere-hc cleanly."
