@AGENTS.md

# Claude-specific rules

AGENTS.md (imported above) is the single source of truth. Put shared rules there, not here.

1. **Read PROGRESS.md first**, before any other work in a session, to find the current phase and open blockers.
2. **Never skip a failing gate.** Fix the cause, or record the blocker in PROGRESS.md and stop. Do not move to the next phase.
3. **Run `go test -race ./...` before committing** (once `go.mod` exists). Do not commit if it fails.
4. **Update PROGRESS.md at the end of each phase:** status, gate result, last commit SHA and any follow-ups.
