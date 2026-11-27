#!/usr/bin/env bash
set -euo pipefail

export PATH="/opt/homebrew/bin:/usr/local/bin:$HOME/go/bin:$PATH"

for bin in go golangci-lint make git python3 claude; do
  if ! command -v "$bin" >/dev/null 2>&1; then
    echo "❌ Missing required tool: $bin"
    exit 1
  fi
done

# Keep macOS awake while sleeping for token resets
if command -v caffeinate >/dev/null 2>&1; then
  caffeinate -i -w "$$" &
fi

MAX_PHASES=8
MAX_TURNS_PER_PHASE=120
MAX_RATE_LIMIT_RETRIES=10
FALLBACK_WAIT_SECS=900       # 15 min fallback if resetsAt is missing
RESET_BUFFER_SECS=60         # extra buffer past resetsAt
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

with open(path, "r", encoding="utf-8", errors="ignore") as f:
    for line in f:
        line = line.strip()
        if not line:
            continue
        try:
            obj = json.loads(line)
        except Exception:
            continue

        if not session_id and isinstance(obj.get("session_id"), str):
            session_id = obj["session_id"]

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
print(f"{1 if rate_limited else 0} {resets_at} {session_id}")
PY
}

for ((i=0; i<MAX_PHASES; i++)); do
  if ! grep -qE "PENDING|IN_PROGRESS" PROGRESS.md; then
    echo "✅ All phases marked DONE in PROGRESS.md."
    exit 0
  fi

  NEXT_PHASE=$(grep -m1 -E "PENDING|IN_PROGRESS" PROGRESS.md)
  echo "============================================================"
  echo "🚀 Starting phase run $((i+1)): $NEXT_PHASE"
  echo "============================================================"

  SESSION_ID=""
  ATTEMPT=0

  while true; do
    ATTEMPT=$((ATTEMPT + 1))
    LOG_FILE=".autopilot-phase-${i}-attempt-${ATTEMPT}.jsonl"
    CLAUDE_RC=0

    if [[ -z "$SESSION_ID" ]]; then
      claude -p "$PROMPT" \
        --model "$MODEL" \
        --permission-mode auto \
        --max-turns "$MAX_TURNS_PER_PHASE" \
        --output-format stream-json \
        --verbose 2>&1 | tee "$LOG_FILE" || CLAUDE_RC=$?
    else
      echo "🔁 Resuming session $SESSION_ID (attempt $ATTEMPT)..."
      claude -p "$RESUME_PROMPT" \
        --resume "$SESSION_ID" \
        --model "$MODEL" \
        --permission-mode auto \
        --max-turns "$MAX_TURNS_PER_PHASE" \
        --output-format stream-json \
        --verbose 2>&1 | tee "$LOG_FILE" || CLAUDE_RC=$?
    fi

    read -r RATE_LIMITED RESETS_AT DETECTED_SID < <(parse_run_log "$LOG_FILE")
    if [[ -n "${DETECTED_SID:-}" ]]; then
      SESSION_ID="$DETECTED_SID"
    fi

    if [[ "$RATE_LIMITED" == "1" ]]; then
      if (( ATTEMPT >= MAX_RATE_LIMIT_RETRIES )); then
        echo "❌ Hit rate limit $ATTEMPT times on the same phase. Exiting."
        exit 1
      fi

      NOW=$(date +%s)
      if (( RESETS_AT > NOW )); then
        WAIT_SECS=$(( RESETS_AT - NOW + RESET_BUFFER_SECS ))
      else
        WAIT_SECS=$FALLBACK_WAIT_SECS
      fi

      WAKE_TIME=$(python3 -c "import datetime; print(datetime.datetime.fromtimestamp($NOW + $WAIT_SECS).strftime('%Y-%m-%d %H:%M:%S'))")
      echo "⏳ Token budget hit. Sleeping ${WAIT_SECS}s until ${WAKE_TIME} (session: ${SESSION_ID:-new})..."
      sleep "$WAIT_SECS"
      continue
    fi

    if (( CLAUDE_RC != 0 )); then
      echo "❌ Claude exited with code $CLAUDE_RC (not a rate limit). Inspect $LOG_FILE."
      exit "$CLAUDE_RC"
    fi

    break
  done

  if [[ -n "$(git status --porcelain)" ]]; then
    echo "❌ Working tree dirty after phase run $((i+1)). Inspect $LOG_FILE and resume."
    exit 1
  fi
done