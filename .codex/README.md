# Codex setup

The agent definitions in `agents/` mirror Flodni's project role names. Codex
uses the active session model unless an agent defines its own model.

Open the checkout as a trusted Codex project and use `/hooks` to review and
trust the project hooks. The hooks need Git, Node.js, Bash and `jq` on
`PATH`. Optional lint checks use the tools already available in the checkout
environment.

Codex and Claude Code share the hook scripts under `../.claude/hooks/`.
The Codex adapter supplies paths from `apply_patch` and returns a denial
for shell commands that the shared guard marks as requiring confirmation.
Those commands still require the owner's review. The shell sandbox and
approval policy remain the enforcement boundary.

The startup and pre-compaction hooks use `$CODEX_HOME/ecc`, which defaults
to `~/.codex/ecc`. Set `ECC_AGENT_DATA_HOME` to choose another data directory.
These hooks do not prune session files. Codex manages its session history,
and the project hooks do not write an end-of-session summary.
