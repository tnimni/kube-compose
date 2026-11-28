#!/usr/bin/env bash
set -euo pipefail

export PATH="/opt/homebrew/bin:/usr/local/bin:$HOME/go/bin:$PATH"

is_valid_uuid() {
  local re='^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
  [[ "${1:-}" =~ $re ]]
}

INITIAL_SESSION_ID=""
if [[ "${1:-}" == "--resume" ]]; then
  if ! is_valid_uuid "${2:-}"; then
    echo "❌ Usage: $0 [--resume <valid-session-uuid>]"
    exit 1
  fi
  INITIAL_SESSION_ID="$2"
fi

for bin in go golangci-lint make git python3 claude; do
  if ! command -v "$bin" >/dev/null 2>&1; then
    echo "❌ Missing required tool: $bin"
    exit 1
  fi
done

if [[ ! -f PROGRESS.md ]]; then
  echo "❌ PROGRESS.md not found in $(pwd). Run this script from the repository root."
  exit 1
fi

# Allow dirty working tree only when explicitly resuming an interrupted session
if [[ -z "$INITIAL_SESSION_ID" && -n "$(git status --porcelain)" ]]; then
  echo "❌ Working tree is dirty before starting. Commit or stash changes first:"
  git status -s
  exit 1
fi

# Keep macOS awake while waiting for token resets
if command -v caffeinate >/dev/null 2>&1; then
  caffeinate -i -w "$$" &
fi

MAX_PHASES=8
MAX_TURNS_PER_PHASE=120
MAX_RATE_LIMIT_RETRIES=10
POLL_INTERVAL_SECS=300       # check every 5 minutes for early manual reset
RESET_BUFFER_SECS=60         # extra buffer past scheduled resetsAt
WAKE_FILE="/tmp/autopilot-wake"
MODEL="opus"                 # or "sonnet" for lower cost

IFS= read -r -d '' PROMPT <<'EOF' || true
You are running autonomously on kube-compose.
1. Read CLAUDE.md, AGENTS.md, PLAN.md, and PROGRESS.md.
2. Pick ONLY the first phase in PROGRESS.md marked PENDING or IN_PROGRESS.
3. Mark it IN_PROGRESS in PROGRESS.md, then implement every deliverable in PLAN.md for that phase cleanly and completely.
4. Run every command in that phase's Verification Gate. If anything fails, debug and fix until every gate command exits 0.
5. Once all gates pass:
   - Run `git status` and ensure no stray binaries or secrets are untracked.
   - Update PROGRESS.md marking this phase DONE with the passing gate summary.
   - Create a clean git commit: `feat(phase-N): <short summary>`.
6. Output a concise final report and exit. Do NOT start the next phase in this session.
EOF

RESUME_PROMPT="Your previous run stopped due to a rate limit. Continue right where you left off in this phase, finish any remaining deliverables and verification gates, update PROGRESS.md to DONE, and commit."

next_phase_info() {
  python3 - <<'PY'
import re, sys

current_phase = None
with open("PROGRESS.md", encoding="utf-8") as f:
    for line in f:
        s = line.strip()
        if "PENDING" in s and "IN_PROGRESS" in s and "DONE" in s:
            continue
        m = re.search(r"Phase\s+(\d+)", s, re.IGNORECASE) or re.match(r"^\|\s*(\d+)\s*\|", s)
        if m:
            current_phase = m.group(1)
        if current_phase is not None and re.search(r"\b(PENDING|IN_PROGRESS)\b", s):
            print(f"{current_phase}\t{s}")
            sys.exit(0)
PY
}

parse_run_log() {
  python3 - "$1" <<'PY'
import json, re, sys

path = sys.argv[1]
final_result_ok = False
final_result_rl = False
last_status_rejected = False
resets_at = 0
session_id = ""

rl_pattern = re.compile(
    r"hit your limit|usage limit|rate limit|out of extra usage|5-hour limit|weekly limit",
    re.IGNORECASE,
)
uuid_pattern = re.compile(
    r"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$"
)

with open(path, "r", encoding="utf-8", errors="ignore") as f:
    for line in f:
        line = line.strip()
        if not line:
            continue
        try:
            obj = json.loads(line)
        except Exception:
            continue

        sid = obj.get("session_id")
        if not session_id and isinstance(sid, str) and uuid_pattern.match(sid.strip()):
            session_id = sid.strip()

        if obj.get("type") == "rate_limit_event":
            info = obj.get("rate_limit_info") or {}
            status = info.get("status")
            if status == "rejected":
                last_status_rejected = True
                if isinstance(info.get("resetsAt"), (int, float)):
                    resets_at = max(resets_at, int(info["resetsAt"]))
            elif status in ("allowed", "allowed_warning"):
                last_status_rejected = False

        elif obj.get("type") == "result":
            is_err = bool(obj.get("is_error", False))
            subtype = str(obj.get("subtype", ""))
            text = str(obj.get("result", ""))
            if not is_err and subtype in ("", "success"):
                final_result_ok = True
                final_result_rl = False
            elif is_err and rl_pattern.search(text):
                final_result_ok = False
                final_result_rl = True

rate_limited = (not final_result_ok) and (final_result_rl or last_status_rejected)
print(f"{1 if rate_limited else 0} {resets_at} {1 if final_result_ok else 0} {session_id or '-'}")
PY
}

sleep_or_wake() {
  local secs="$1"
  local end=$(( $(date +%s) + secs ))
  while (( $(date +%s) < end )); do
    if [[ -f "$WAKE_FILE" ]]; then
      rm -f "$WAKE_FILE"
      echo "⚡ Manual wake trigger ($WAKE_FILE) detected; checking token status now..."
      return 0
    fi
    sleep 5
  done
}

probe_claude_available() {
  local probe_log rc probe_rl probe_resets probe_ok _
  probe_log=$(mktemp "${TMPDIR:-/tmp}/autopilot-probe.XXXXXX")
  rc=0

  claude -p "Reply OK" \
    --model "$MODEL" \
    --max-turns 1 \
    --tools "" \
    --no-session-persistence \
    --output-format stream-json \
    --verbose </dev/null >"$probe_log" 2>&1 || rc=$?

  read -r probe_rl probe_resets probe_ok _ < <(parse_run_log "$probe_log") || true
  rm -f "$probe_log"

  probe_rl="${probe_rl:-1}"
  probe_resets="${probe_resets:-0}"
  probe_ok="${probe_ok:-0}"

  if (( rc == 0 )) && [[ "$probe_rl" == "0" && "$probe_ok" == "1" ]]; then
    return 0
  fi

  if (( probe_resets > RESETS_AT )); then
    RESETS_AT=$probe_resets
    TARGET_WAKE=$(( RESETS_AT + RESET_BUFFER_SECS ))
  fi
  return 1
}

for ((i=0; i<MAX_PHASES; i++)); do
  PHASE_INFO=$(next_phase_info)
  if [[ -z "$PHASE_INFO" ]]; then
    echo "✅ All phases marked DONE in PROGRESS.md."
    exit 0
  fi

  IFS=$'\t' read -r PHASE_NUM NEXT_PHASE <<< "$PHASE_INFO"
  echo "============================================================"
  echo "🚀 Starting Phase ${PHASE_NUM}: ${NEXT_PHASE}"
  echo "============================================================"

  SESSION_ID=""
  if [[ -n "$INITIAL_SESSION_ID" ]]; then
    SESSION_ID="$INITIAL_SESSION_ID"
    INITIAL_SESSION_ID=""
  fi
  ATTEMPT=0

  while true; do
    ATTEMPT=$((ATTEMPT + 1))
    LOG_FILE=".autopilot-phase-${PHASE_NUM}-attempt-${ATTEMPT}.jsonl"
    CLAUDE_RC=0

    if is_valid_uuid "$SESSION_ID"; then
      echo "🔁 Resuming session $SESSION_ID (attempt $ATTEMPT)..."
      claude -p "$RESUME_PROMPT" \
        --resume "$SESSION_ID" \
        --model "$MODEL" \
        --permission-mode auto \
        --max-turns "$MAX_TURNS_PER_PHASE" \
        --output-format stream-json \
        --verbose 2>&1 | tee "$LOG_FILE" || CLAUDE_RC=$?
    else
      claude -p "$PROMPT" \
        --model "$MODEL" \
        --permission-mode auto \
        --max-turns "$MAX_TURNS_PER_PHASE" \
        --output-format stream-json \
        --verbose 2>&1 | tee "$LOG_FILE" || CLAUDE_RC=$?
    fi

    read -r RATE_LIMITED RESETS_AT RESULT_OK DETECTED_SID < <(parse_run_log "$LOG_FILE") || true
    RATE_LIMITED="${RATE_LIMITED:-0}"
    RESETS_AT="${RESETS_AT:-0}"
    RESULT_OK="${RESULT_OK:-0}"
    if is_valid_uuid "${DETECTED_SID:-}"; then
      SESSION_ID="$DETECTED_SID"
    fi

    if [[ "$RATE_LIMITED" == "1" ]]; then
      if (( ATTEMPT >= MAX_RATE_LIMIT_RETRIES )); then
        echo "❌ Hit rate limit $ATTEMPT times on Phase ${PHASE_NUM}. Exiting."
        exit 1
      fi

      rm -f "$WAKE_FILE"
      NOW=$(date +%s)
      if (( RESETS_AT > NOW )); then
        TARGET_WAKE=$(( RESETS_AT + RESET_BUFFER_SECS ))
        WAKE_TIME=$(python3 -c "import datetime; print(datetime.datetime.fromtimestamp($TARGET_WAKE).strftime('%Y-%m-%d %H:%M:%S'))")
        echo "⏳ Token budget hit. Scheduled reset: ${WAKE_TIME}. Checking every ${POLL_INTERVAL_SECS}s (or run 'touch ${WAKE_FILE}' to check now)..."
      else
        TARGET_WAKE=0
        echo "⏳ Token budget hit (no reset timestamp). Checking every ${POLL_INTERVAL_SECS}s (or run 'touch ${WAKE_FILE}' to check now)..."
      fi

      while true; do
        NOW=$(date +%s)
        SLEEP_SECS=$POLL_INTERVAL_SECS

        if (( TARGET_WAKE > 0 )); then
          REMAINING=$(( TARGET_WAKE - NOW ))
          if (( REMAINING <= 0 )); then
            echo "⏰ Scheduled reset time reached. Resuming..."
            break
          fi
          if (( REMAINING < SLEEP_SECS )); then
            SLEEP_SECS=$REMAINING
          fi
        fi

        sleep_or_wake "$SLEEP_SECS"

        if (( TARGET_WAKE > 0 && $(date +%s) >= TARGET_WAKE )); then
          echo "⏰ Scheduled reset time reached. Resuming..."
          break
        fi

        echo "🔎 Probing Claude ($MODEL) for token availability..."
        if probe_claude_available; then
          echo "✅ Token budget is available again! Resuming early..."
          break
        fi
        echo "⏳ Still rate-limited. Next check in ${POLL_INTERVAL_SECS}s..."
      done
      continue
    fi

    if (( CLAUDE_RC != 0 )); then
      echo "❌ Claude exited with code $CLAUDE_RC (not a rate limit). Inspect $LOG_FILE."
      exit "$CLAUDE_RC"
    fi

    break
  done

  if [[ -n "$(git status --porcelain)" ]]; then
    echo "❌ Working tree dirty after Phase ${PHASE_NUM}. Inspect $LOG_FILE and resume."
    exit 1
  fi
done