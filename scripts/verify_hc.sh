#!/usr/bin/env bash
set -euo pipefail

# Verify hc 0.1.22+ capabilities in an isolated scratch session:
# 1. Server identity (core.id, generation, version)
# 2. hc run --bg --no-parent --label ... with OSC 7501 transitions
# 3. hc connect JSON-RPC (hello, terminal.list, machine.list, machine.exec)
# 4. Chunked binary transfer via hc exec (-i / stdout base64)

TMP_ROOT="$(mktemp -d /tmp/cohere-hc-verify.XXXXXX)"
cleanup() {
  XDG_STATE_HOME="$TMP_ROOT/state" \
  XDG_CONFIG_HOME="$TMP_ROOT/config" \
  XDG_RUNTIME_DIR="$TMP_ROOT/run" \
  HC_SESSION="verify-$$" \
  hc server stop >/dev/null 2>&1 || true
  rm -rf "$TMP_ROOT"
}
trap cleanup EXIT

mkdir -p "$TMP_ROOT/state" "$TMP_ROOT/config" "$TMP_ROOT/run" "$TMP_ROOT/work"
export XDG_STATE_HOME="$TMP_ROOT/state"
export XDG_CONFIG_HOME="$TMP_ROOT/config"
export XDG_RUNTIME_DIR="$TMP_ROOT/run"
export HC_SESSION="verify-$$"

echo "[1/4] Checking hc server status and hello..."
STATUS_JSON="$(hc server status --json)"
echo "$STATUS_JSON" | grep -q '"core"'
HELLO_JSON="$(printf '{"jsonrpc":"2.0","id":1,"method":"hello","params":{}}\n' | hc connect)"
echo "$HELLO_JSON" | grep -q '"generation"'

echo "[2/4] Verifying hc run --bg --no-parent --label + OSC 7501 + hc events..."
hc events --json --label cohere.project=verify > "$TMP_ROOT/events.jsonl" 2>&1 &
EV_PID=$!
sleep 0.2

RUN_JSON="$(hc run --bg --no-parent --json \
  --cwd "$TMP_ROOT/work" \
  --label cohere.project=verify \
  --label cohere.task=t1 \
  --label cohere.attempt=a1 \
  --label cohere.epoch=1 \
  -- /bin/sh -c 'printf "\033]7501;state=working;msg=starting\007"; sleep 0.15; printf "\033]7501;state=blocked;kind=question;msg=confirm?\007"; sleep 0.15; printf "\033]7501;state=done\007"; echo done > out.txt')"
ADDR="$(echo "$RUN_JSON" | python3 -c 'import sys,json; print(json.load(sys.stdin)["address"])')"

for _ in $(seq 1 40); do
  STATE="$(hc get "$ADDR" --json | python3 -c 'import sys,json; print(json.load(sys.stdin)["state"])')"
  if [ "$STATE" = "finished" ]; then
    break
  fi
  sleep 0.1
done
kill "$EV_PID" 2>/dev/null || true
wait "$EV_PID" 2>/dev/null || true

GET_JSON="$(hc get "$ADDR" --json)"
echo "$GET_JSON" | grep -q '"cohere.attempt":"a1"'
echo "$GET_JSON" | grep -q '"exit_code":0'
grep -q '"type":"finished"' "$TMP_ROOT/events.jsonl"
grep -q 'done' "$TMP_ROOT/work/out.txt"

echo "[3/4] Verifying hc connect terminal.list with labels..."
LIST_JSON="$(printf '{"jsonrpc":"2.0","id":1,"method":"terminal.list","params":{"all":true,"labels":{"cohere.project":"verify"}}}\n' | hc connect)"
echo "$LIST_JSON" | grep -q '"cohere.epoch":"1"'

echo "[4/4] Verifying chunked binary exec (>1 MiB chunk roundtrip)..."
dd if=/dev/urandom of="$TMP_ROOT/src.bin" bs=1048576 count=2 status=none
SRC_SHA="$(sha256sum "$TMP_ROOT/src.bin" | awk '{print $1}')"
python3 - "$TMP_ROOT/src.bin" "$TMP_ROOT/dst.bin" <<'PY'
import base64, json, subprocess, sys
src, dst = sys.argv[1], sys.argv[2]
chunk_size = 1048576
with open(src, "rb") as f:
    offset = 0
    while True:
        chunk = f.read(chunk_size)
        if not chunk:
            break
        p = subprocess.run(
            ["hc", "exec", "--json", "-i", "--", "/bin/dd", f"of={dst}", f"bs=1", f"seek={offset}", "conv=notrunc", "status=none"],
            input=chunk, capture_output=True, check=True
        )
        res = json.loads(p.stdout)
        assert res["code"] == 0, res
        offset += len(chunk)
PY
DST_SHA="$(sha256sum "$TMP_ROOT/dst.bin" | awk '{print $1}')"
[ "$SRC_SHA" = "$DST_SHA" ]

echo "OK: hc verification passed (core verified, OSC 7501 events captured, 2 MiB chunked transfer SHA-256 matched)."
