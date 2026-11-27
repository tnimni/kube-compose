#!/usr/bin/env bash
set -euo pipefail

MAX_PHASES=8
MAX_TURNS_PER_PHASE=120
MAX_BUDGET_PER_PHASE=10.00   # USD cap per phase (adjust to taste)
MODEL="opus"                 # or "sonnet" for lower cost

for ((i=0; i<MAX_PHASES; i++)); do
  # Stop automatically once no PENDING/IN_PROGRESS phases remain
  if ! grep -qE "PENDING|IN_PROGRESS" PROGRESS.md; then
    echo "✅ All phases marked DONE in PROGRESS.md."
    exit 0
  fi

  NEXT_PHASE=$(grep -m1 -E "PENDING|IN_PROGRESS" PROGRESS.md)
  echo "============================================================"
  echo "🚀 Starting run $((i+1)): $NEXT_PHASE"
  echo "============================================================"

  PROMPT=$(cat <<'EOF'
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
)

  # Explicitly set --permission-mode because headless `claude -p` defaults to `default`
  claude -p "$PROMPT" \
    --model "$MODEL" \
    --permission-mode auto \
    --max-turns "$MAX_TURNS_PER_PHASE" \
    --max-budget-usd "$MAX_BUDGET_PER_PHASE" \
    --output-format stream-json \
    --verbose | tee ".autopilot-phase-${i}.jsonl"

  # Safety check: verify git working tree is clean before advancing
  if [[ -n "$(git status --porcelain)" ]]; then
    echo "❌ Working tree dirty after run $((i+1)). Inspect .autopilot-phase-${i}.jsonl and resume."
    exit 1
  fi
done