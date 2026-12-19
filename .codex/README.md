# Codex setup

Flodni's custom Codex subagents in `agents/` require access to
`gpt-6.3-astra`. These settings apply only to this project and leave the
main session's default model unchanged. Reasoning effort varies by role.

- `low` — `scout`
- `medium` — `build-error-resolver`, `go-build-resolver`, `refactor-cleaner`
- `high` — `advisor`, `code-reviewer`, `go-reviewer`, `implementer`,
  `infra-reviewer`, `security-reviewer`, `silent-failure-hunter`, `tdd-guide`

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
