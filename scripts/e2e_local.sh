#!/usr/bin/env bash
set -euo pipefail

# Scenario 1 E2E verification:
# Pure local non-Git directory + live `cohere-hc coord serve --local` + live `hc` session:
# 1. Start coordinator in --local mode against isolated scratch hc session
# 2. Verify `cohere-hc doctor`
# 3. Register ordinary non-Git folder as StorageDomain mount with sentinel
# 4. Create project, goal, plan (with OSC 7501 output + artifact + human review)
# 5. Approve plan -> live hc executes command -> verify artifacts -> human review sign-off -> task done
# 6. Verify `cohere-hc mod snapshot`, `mod events`, and online `coord backup`

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$REPO_ROOT/cohere-hc"
[ -x "$BIN" ] || { echo "Build ./cohere-hc first"; exit 1; }

TMP_ROOT="$(mktemp -d /tmp/chc-e2e.XXXXXX)"
COORD_PID=""
cleanup() {
  if [ -n "$COORD_PID" ]; then
    kill "$COORD_PID" 2>/dev/null || true
    wait "$COORD_PID" 2>/dev/null || true
  fi
  XDG_STATE_HOME="$TMP_ROOT/st" \
  XDG_CONFIG_HOME="$TMP_ROOT/cf" \
  XDG_RUNTIME_DIR="$TMP_ROOT/rn" \
  HC_SESSION="e2e" \
  hc server stop >/dev/null 2>&1 || true
  rm -rf "$TMP_ROOT"
}
trap cleanup EXIT

mkdir -p "$TMP_ROOT/st" "$TMP_ROOT/cf" "$TMP_ROOT/rn" "$TMP_ROOT/work" "$TMP_ROOT/cohere-state"
export XDG_STATE_HOME="$TMP_ROOT/st"
export XDG_CONFIG_HOME="$TMP_ROOT/cf"
export XDG_RUNTIME_DIR="$TMP_ROOT/rn"
export HC_SESSION="e2e"
export COHERE_HC_CONFIG="$TMP_ROOT/cf/cohere-hc/client.json"
export COHERE_HC_STATE_DIR="$TMP_ROOT/cohere-state"

# Ordinary non-Git folder with sentinel + input CSV
echo "cohere-sentinel" > "$TMP_ROOT/work/.sentinel"
SENT_SHA="$(sha256sum "$TMP_ROOT/work/.sentinel" | awk '{print $1}')"
printf "id,score\n1,95\n2,88\n" > "$TMP_ROOT/work/input.csv"

echo "[1/6] Starting cohere-hc coordinator (--local)..."
"$BIN" coord serve --local --listen 127.0.0.1:0 --state-dir "$COHERE_HC_STATE_DIR" --interval 250ms >"$TMP_ROOT/coord.log" 2>&1 &
COORD_PID=$!

for _ in $(seq 1 40); do
  if [ -f "$COHERE_HC_CONFIG" ]; then
    break
  fi
  sleep 0.1
done
[ -f "$COHERE_HC_CONFIG" ] || { cat "$TMP_ROOT/coord.log"; exit 1; }

echo "[2/6] Running cohere-hc doctor..."
"$BIN" doctor | grep -q '"ok": true'

echo "[3/6] Registering local StorageDomain & verified mount (non-Git folder)..."
HOST_ID="$("$BIN" host ls | python3 -c 'import sys,json; print(json.load(sys.stdin)[0]["id"])')"
"$BIN" domain create --id local --name "Local Study" >/dev/null
"$BIN" mount add --host "$HOST_ID" --domain local --root study --path "$TMP_ROOT/work" --rw rw --sentinel .sentinel --sentinel-sha "$SENT_SHA" >/dev/null

echo "[4/6] Creating project, goal, and plan..."
PROJ_ID="$("$BIN" project create --name "nongit-study" --hosts "$HOST_ID" | python3 -c 'import sys,json; print(json.load(sys.stdin)["result"]["id"])')"
GOAL_ID="$("$BIN" goal create --project "$PROJ_ID" --title "Summarize CSV" | python3 -c 'import sys,json; print(json.load(sys.stdin)["result"]["id"])')"

python3 - "$GOAL_ID" "$TMP_ROOT/plan.json" <<'PY'
import json, sys
goal_id, out_path = sys.argv[1], sys.argv[2]
plan = {
    "goal_id": goal_id,
    "summary": "Compute line count on non-Git folder",
    "tasks": [
        {
            "id": "task-sum",
            "title": "Summarize input.csv",
            "command": ["/bin/sh", "-c", r"printf '\033]7501;state=working;msg=counting\007'; wc -l input.csv > summary.txt; printf '\033]7501;state=done\007'"],
            "workdir_uri": "local/study",
            "inputs": [{"uri": "local/study:input.csv", "required": True}],
            "outputs": [{"uri": "local/study:summary.txt", "required": True}],
            "requires_human_review": True,
        }
    ],
}
with open(out_path, "w") as f:
    json.dump(plan, f, indent=2)
PY

PLAN_APP_ID="$("$BIN" plan create --file "$TMP_ROOT/plan.json" | python3 -c 'import sys,json; print(json.load(sys.stdin)["result"]["approval"]["id"])')"

echo "[5/6] Approving plan & waiting for live hc execution + verification..."
"$BIN" approve plan "$PLAN_APP_ID" >/dev/null

REVIEW_APP_ID=""
for _ in $(seq 1 60); do
  REVIEW_APP_ID="$("$BIN" approve ls | python3 -c 'import sys,json; apps=json.load(sys.stdin); print(next((a["id"] for a in apps if a["type"]=="artifact_review"), ""))')"
  if [ -n "$REVIEW_APP_ID" ]; then
    break
  fi
  sleep 0.2
done
[ -n "$REVIEW_APP_ID" ] || { echo "Timed out waiting for artifact_review"; "$BIN" task ls; cat "$TMP_ROOT/coord.log"; exit 1; }

"$BIN" approve review "$REVIEW_APP_ID" --note "verified output" >/dev/null
TASK_STATUS="$("$BIN" task ls | python3 -c 'import sys,json; print(json.load(sys.stdin)[0]["status"])')"
[ "$TASK_STATUS" = "done" ] || { echo "Expected done, got $TASK_STATUS"; exit 1; }
grep -q "3 input.csv" "$TMP_ROOT/work/summary.txt"

echo "[6/6] Verifying Herdr Mod thin client commands & online SQLite backup..."
"$BIN" mod snapshot | grep -q '"task-sum"'
"$BIN" mod events --since 0 | grep -q '"plan.approved"'
"$BIN" coord backup --dest "$TMP_ROOT/backup.db" >/dev/null
[ -s "$TMP_ROOT/backup.db" ]

echo "OK: Scenario 1 live hc E2E passed (non-Git folder, OSC 7501, verified artifact review, mod snapshot/events, online backup)."
