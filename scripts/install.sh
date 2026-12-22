#!/usr/bin/env bash
set -euo pipefail

# Standalone cohere-hc role-based installer.
# Roles:
#   --role local       Install binary + Herdr Mod/Layout + local coordinator service
#   --role desktop     Install binary + Herdr Mod/Layout only
#   --role coordinator Install binary + coordinator user service (systemd / launchd)
# Note: Execution nodes do NOT need this installer — they only require `hc`.

ROLE="local"
PREFIX="${COHERE_HC_BIN_DIR:-$HOME/.local/bin}"
HERDR_CFG="${HERDR_APP_CONFIG_DIR:-$HOME/.config/herdr-app}"
LISTEN="${COHERE_HC_LISTEN:-127.0.0.1:7420}"
STATE_DIR="${COHERE_HC_STATE_DIR:-$HOME/.local/state/cohere-hc}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --role) ROLE="$2"; shift 2 ;;
    --bin-dir) PREFIX="$2"; shift 2 ;;
    --listen) LISTEN="$2"; shift 2 ;;
    --state-dir) STATE_DIR="$2"; shift 2 ;;
    -h|--help)
      echo "Usage: $0 [--role local|desktop|coordinator] [--bin-dir DIR] [--listen ADDR] [--state-dir DIR]"
      exit 0
      ;;
    *) echo "Unknown flag: $1" >&2; exit 2 ;;
  esac
done

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
mkdir -p "$PREFIX"

echo "[1/3] Building static cohere-hc binary (CGO_ENABLED=0)..."
(cd "$REPO_ROOT" && CGO_ENABLED=0 go build -o "$PREFIX/cohere-hc" ./cmd/cohere-hc)
chmod 0755 "$PREFIX/cohere-hc"
echo "Installed binary -> $PREFIX/cohere-hc"

if [[ "$ROLE" == "desktop" || "$ROLE" == "local" ]]; then
  echo "[2/3] Linking Herdr Mod and Layout into $HERDR_CFG..."
  mkdir -p "$HERDR_CFG/mods" "$HERDR_CFG/layouts"
  ln -sfn "$REPO_ROOT/herdr/mods/cohere-hc" "$HERDR_CFG/mods/cohere-hc"
  ln -sfn "$REPO_ROOT/herdr/layouts/cohere-hc.json" "$HERDR_CFG/layouts/cohere-hc.json"
  echo "Linked Mod    -> $HERDR_CFG/mods/cohere-hc"
  echo "Linked Layout -> $HERDR_CFG/layouts/cohere-hc.json"
fi

if [[ "$ROLE" == "coordinator" || "$ROLE" == "local" ]]; then
  echo "[3/3] Generating user coordinator service configuration..."
  LOCAL_FLAG=""
  if [[ "$ROLE" == "local" ]]; then
    LOCAL_FLAG="--local"
  fi
  OS="$(uname -s)"
  if [[ "$OS" == "Linux" ]]; then
    UNIT_DIR="$HOME/.config/systemd/user"
    mkdir -p "$UNIT_DIR"
    cat > "$UNIT_DIR/cohere-hc-coord.service" <<EOF
[Unit]
Description=Cohere HC Coordinator
After=network-online.target

[Service]
Type=simple
ExecStart=$PREFIX/cohere-hc coord serve --listen $LISTEN --state-dir $STATE_DIR $LOCAL_FLAG
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
EOF
    echo "Wrote systemd user unit -> $UNIT_DIR/cohere-hc-coord.service"
    echo "To enable: systemctl --user daemon-reload && systemctl --user enable --now cohere-hc-coord.service"
    if command -v loginctl >/dev/null 2>&1; then
      LINGER="$(loginctl show-user "$USER" -p Linger --value 2>/dev/null || echo unknown)"
      if [[ "$LINGER" != "yes" ]]; then
        echo "NOTE: systemd lingering is '$LINGER'. For background survival after logout, an admin can run:"
        echo "  sudo loginctl enable-linger $USER"
      fi
    fi
  elif [[ "$OS" == "Darwin" ]]; then
    PLIST_DIR="$HOME/Library/LaunchAgents"
    mkdir -p "$PLIST_DIR"
    cat > "$PLIST_DIR/dev.cohere.hc.coord.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>dev.cohere.hc.coord</string>
  <key>ProgramArguments</key>
  <array>
    <string>$PREFIX/cohere-hc</string>
    <string>coord</string>
    <string>serve</string>
    <string>--listen</string><string>$LISTEN</string>
    <string>--state-dir</string><string>$STATE_DIR</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
</dict>
</plist>
EOF
    echo "Wrote launchd plist -> $PLIST_DIR/dev.cohere.hc.coord.plist"
  fi
fi

echo "Done! Run 'cohere-hc doctor' to verify hc, SQLite WAL, and coordinator health."
