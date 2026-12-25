#!/usr/bin/env bash
set -euo pipefail

# Standalone cohere-hc role-based installer (V2 elastic single/cluster + witness).
# Roles:
#   --role local       Install binary + Herdr Mod/Layout + local single-node coordinator service
#   --role desktop     Install binary + Herdr Mod/Layout + sync agent skills (--target all; add --with-worker for zero-sshd outbound worker)
#   --role worker      Install binary + outbound reverse_hc worker service (zero sshd; ideal for macOS/laptops)
#   --role coordinator Install binary + coordinator user service (supports single or Raft cluster)
#   --role witness     Install binary + lightweight Raft voting witness service (zero hc, no scheduling)
# Note: Passive SSH execution nodes do NOT need this installer — they only require `hc`.

ROLE="local"
PREFIX="${COHERE_HC_BIN_DIR:-$HOME/.local/bin}"
HERDR_CFG="${HERDR_APP_HOME:-${HERDR_APP_CONFIG_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/herdr-app}}"
LISTEN="${COHERE_HC_LISTEN:-}"
STATE_DIR="${COHERE_HC_STATE_DIR:-$HOME/.local/state/cohere-hc}"
MODE=""
TRANSPORT=""
SSH_BIN="${COHERE_HC_SSH_BIN:-}"
SSH_PORT="${COHERE_HC_SSH_PORT:-}"
LT_TORR=""
LT_TIMES=""
LT_TIMEOUT=""
NODE_ID=""
RAFT_ADDR=""
ADVERTISE_HTTP=""
BOOTSTRAP=0
JOIN_URL=""
WRITE_CLIENT_CONFIG=0
INSTALL_SKILLS="auto"
SKILL_TARGET="all"
WITH_WORKER=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --role) ROLE="$2"; shift 2 ;;
    --bin-dir) PREFIX="$2"; shift 2 ;;
    --listen) LISTEN="$2"; shift 2 ;;
    --state-dir) STATE_DIR="$2"; shift 2 ;;
    --mode) MODE="$2"; shift 2 ;;
    --transport) TRANSPORT="$2"; shift 2 ;;
    --ssh-bin) SSH_BIN="$2"; shift 2 ;;
    --ssh-port) SSH_PORT="$2"; shift 2 ;;
    --lt-torr) LT_TORR="$2"; shift 2 ;;
    --lt-times) LT_TIMES="$2"; shift 2 ;;
    --lt-timeout) LT_TIMEOUT="$2"; shift 2 ;;
    --node-id) NODE_ID="$2"; shift 2 ;;
    --raft-addr) RAFT_ADDR="$2"; shift 2 ;;
    --advertise-http) ADVERTISE_HTTP="$2"; shift 2 ;;
    --bootstrap) BOOTSTRAP=1; shift ;;
    --join) JOIN_URL="$2"; shift 2 ;;
    --write-client-config) WRITE_CLIENT_CONFIG=1; shift ;;
    --install-skills) INSTALL_SKILLS=1; shift ;;
    --no-install-skills) INSTALL_SKILLS=0; shift ;;
    --target|--skill-target) SKILL_TARGET="$2"; INSTALL_SKILLS=1; shift 2 ;;
    --with-worker) WITH_WORKER=1; shift ;;
    -h|--help)
      echo "Usage: $0 [--role local|desktop|worker|coordinator|witness] [--with-worker] [--mode single|cluster] [--transport auto|hc|ssh]"
      echo "          [--ssh-bin PATH] [--ssh-port PORT] [--listen ADDR] [--raft-addr ADDR] [--advertise-http URL] [--node-id ID] [--bootstrap | --join URL]"
      echo "          [--write-client-config] [--install-skills|--no-install-skills] [--target TARGETS] [--bin-dir DIR] [--state-dir DIR]"
      exit 0
      ;;
    *) echo "Unknown flag: $1" >&2; exit 2 ;;
  esac
done

case "$ROLE" in
  local|desktop|worker|coordinator|witness) ;;
  *) echo "Unknown role: $ROLE (expected local|desktop|worker|coordinator|witness)" >&2; exit 2 ;;
esac

if [[ "$INSTALL_SKILLS" == "auto" ]]; then
  if [[ "$ROLE" == "witness" ]]; then
    INSTALL_SKILLS=0
  else
    INSTALL_SKILLS=1
  fi
fi

TOTAL_STEPS=1
if [[ "$ROLE" == "desktop" || "$ROLE" == "local" ]]; then
  TOTAL_STEPS=$((TOTAL_STEPS + 1))
fi
if [[ "$INSTALL_SKILLS" -eq 1 ]]; then
  TOTAL_STEPS=$((TOTAL_STEPS + 1))
fi
if [[ "$ROLE" == "coordinator" || "$ROLE" == "local" || "$ROLE" == "witness" ]]; then
  TOTAL_STEPS=$((TOTAL_STEPS + 1))
fi
if [[ "$ROLE" == "worker" || "$WITH_WORKER" -eq 1 ]]; then
  TOTAL_STEPS=$((TOTAL_STEPS + 1))
fi
STEP=0

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
mkdir -p "$PREFIX"

STEP=$((STEP + 1))
echo "[$STEP/$TOTAL_STEPS] Building static cohere-hc binary (CGO_ENABLED=0)..."
(cd "$REPO_ROOT" && CGO_ENABLED=0 go build -o "$PREFIX/cohere-hc" ./cmd/cohere-hc)
chmod 0755 "$PREFIX/cohere-hc"
echo "Installed binary -> $PREFIX/cohere-hc"

if [[ "$ROLE" == "desktop" || "$ROLE" == "local" ]]; then
  STEP=$((STEP + 1))
  echo "[$STEP/$TOTAL_STEPS] Linking Herdr Mod and Layout into $HERDR_CFG..."
  mkdir -p "$HERDR_CFG/mods" "$HERDR_CFG/layouts"
  ln -sfn "$REPO_ROOT/herdr/mods/cohere-hc" "$HERDR_CFG/mods/cohere-hc"
  ln -sfn "$REPO_ROOT/herdr/layouts/cohere-hc.json" "$HERDR_CFG/layouts/cohere-hc.json"
  echo "Linked Mod    -> $HERDR_CFG/mods/cohere-hc"
  echo "Linked Layout -> $HERDR_CFG/layouts/cohere-hc.json"
fi

if [[ "$INSTALL_SKILLS" -eq 1 ]]; then
  STEP=$((STEP + 1))
  echo "[$STEP/$TOTAL_STEPS] Syncing cohere-hc agent skills (--target $SKILL_TARGET)..."
  HERDR_APP_HOME="$HERDR_CFG" "$PREFIX/cohere-hc" skill install --target "$SKILL_TARGET" >/dev/null
  if [[ "$SKILL_TARGET" == "all" ]]; then
    echo "Synced skills -> Claude/Codex/Grok/Copilot/Gemini/Antigravity/Pi/OpenCode/Cursor/.agents, herdr-core templates, and $HERDR_CFG/AGENTS.local.md"
  else
    echo "Synced skills -> --target $SKILL_TARGET"
  fi
fi

if [[ "$ROLE" == "coordinator" || "$ROLE" == "local" || "$ROLE" == "witness" ]]; then
  STEP=$((STEP + 1))
  echo "[$STEP/$TOTAL_STEPS] Generating user service configuration..."
  UNIT_NAME="cohere-hc-coord"
  PLIST_LABEL="dev.cohere.hc.coord"
  EXTRA_ARGS=""

  if [[ "$ROLE" == "local" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --local"
  elif [[ "$ROLE" == "witness" ]]; then
    UNIT_NAME="cohere-hc-witness"
    PLIST_LABEL="dev.cohere.hc.witness"
    EXTRA_ARGS="$EXTRA_ARGS --witness"
  fi

  if [[ -n "$LISTEN" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --listen $LISTEN"
  fi
  if [[ -n "$MODE" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --mode $MODE"
  fi
  if [[ -n "$TRANSPORT" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --transport $TRANSPORT"
  fi
  if [[ -n "$NODE_ID" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --node-id $NODE_ID"
  fi
  if [[ -n "$RAFT_ADDR" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --raft-addr $RAFT_ADDR"
  fi
  if [[ "$WRITE_CLIENT_CONFIG" -eq 1 ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --write-client-config"
  fi
  if [[ -n "$SSH_BIN" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --ssh-bin $SSH_BIN"
  fi
  if [[ -n "$SSH_PORT" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --ssh-port $SSH_PORT"
  fi
  if [[ -n "$LT_TORR" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --lt-torr $LT_TORR"
  fi
  if [[ -n "$LT_TIMES" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --lt-times $LT_TIMES"
  fi
  if [[ -n "$LT_TIMEOUT" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --lt-timeout $LT_TIMEOUT"
  fi
  if [[ -n "$ADVERTISE_HTTP" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --advertise-http $ADVERTISE_HTTP"
  fi
  if [[ "$BOOTSTRAP" -eq 1 ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --bootstrap"
  fi
  if [[ -n "$JOIN_URL" ]]; then
    EXTRA_ARGS="$EXTRA_ARGS --join $JOIN_URL"
  fi

  OS="$(uname -s)"
  if [[ "$OS" == "Linux" ]]; then
    UNIT_DIR="$HOME/.config/systemd/user"
    mkdir -p "$UNIT_DIR"
    cat > "$UNIT_DIR/${UNIT_NAME}.service" <<EOF
[Unit]
Description=Cohere HC (${ROLE})
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment="PATH=$PREFIX:%h/.local/bin:/usr/local/bin:/usr/bin:/bin"
ExecStart=$PREFIX/cohere-hc coord serve --state-dir $STATE_DIR$EXTRA_ARGS
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
EOF
    echo "Wrote systemd user unit -> $UNIT_DIR/${UNIT_NAME}.service"
    echo "To enable: systemctl --user daemon-reload && systemctl --user enable --now ${UNIT_NAME}.service"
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
    cat > "$PLIST_DIR/${PLIST_LABEL}.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>${PLIST_LABEL}</string>
  <key>ProgramArguments</key>
  <array>
    <string>/bin/sh</string>
    <string>-c</string>
    <string>exec "$PREFIX/cohere-hc" coord serve --state-dir "$STATE_DIR"$EXTRA_ARGS</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
</dict>
</plist>
EOF
    echo "Wrote launchd plist -> $PLIST_DIR/${PLIST_LABEL}.plist"
  fi
fi

if [[ "$ROLE" == "worker" || "$WITH_WORKER" -eq 1 ]]; then
  STEP=$((STEP + 1))
  echo "[$STEP/$TOTAL_STEPS] Generating outbound reverse_hc worker service configuration..."
  OS="$(uname -s)"
  if [[ "$OS" == "Linux" ]]; then
    UNIT_DIR="$HOME/.config/systemd/user"
    mkdir -p "$UNIT_DIR"
    cat > "$UNIT_DIR/cohere-hc-worker.service" <<EOF
[Unit]
Description=Cohere HC Outbound Worker Bridge (ephemeral reverse_hc)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment="PATH=$PREFIX:%h/.local/bin:/usr/local/bin:/usr/bin:/bin"
ExecStart=$PREFIX/cohere-hc worker --ephemeral=true --schedule-mode overflow
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
EOF
    echo "Wrote systemd user unit -> $UNIT_DIR/cohere-hc-worker.service"
    echo "To enable: systemctl --user daemon-reload && systemctl --user enable --now cohere-hc-worker.service"
  elif [[ "$OS" == "Darwin" ]]; then
    PLIST_DIR="$HOME/Library/LaunchAgents"
    mkdir -p "$PLIST_DIR"
    cat > "$PLIST_DIR/dev.cohere.hc.worker.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>dev.cohere.hc.worker</string>
  <key>ProgramArguments</key>
  <array>
    <string>/bin/sh</string>
    <string>-c</string>
    <string>exec "$PREFIX/cohere-hc" worker --ephemeral=true --schedule-mode overflow</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
</dict>
</plist>
EOF
    echo "Wrote launchd plist -> $PLIST_DIR/dev.cohere.hc.worker.plist"
    echo "To enable: launchctl load -w $PLIST_DIR/dev.cohere.hc.worker.plist"
  fi
fi

echo "Done! Run 'cohere-hc doctor' to verify hc, SSH, Raft cluster, SQLite WAL, and coordinator health."
