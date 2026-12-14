# Fixture Provenance

## `transcript.jsonl`

| Field | Value |
|-------|-------|
| Producer | Antigravity CLI **1.5.22** (`antigravity acp --process-per-session`, Conductor ACP host) |
| Source path | `~/.gemini/antigravity-cli/brain/<uuid>/.system_generated/logs/transcript.jsonl` |
| Captured | 2026-12-08 |
| Model in transcript | `gemini-4-neon-xhigh` |

### Structure preserved verbatim from Antigravity CLI output

- Step envelope keys: `step_index`, `source`, `type`, `status`, `created_at`, `model`, `input_tokens`, `cache_read_tokens`, `output_tokens`, `thinking`, `content`, `tool_calls`, `error`.
- Conductor `<USER_REQUEST>` / `<system_instruction>` / `<ADDITIONAL_METADATA>` envelope on `USER_INPUT` (step 0), plus plain CLI `USER_INPUT` (step 6).
- `PLANNER_RESPONSE` with `thinking` (excluded from Ledger) and `tool_calls` whose `args` values are JSON-encoded strings (step 1).
- Positional FIFO `GENERIC` tool results: one successful `run_command` (step 2) and one failed `read_file` with `status: "ERROR"` and `error` (step 3).
- `SYSTEM_MESSAGE` step (step 4).
- Final `PLANNER_RESPONSE` replies (steps 5 and 7).

### Anonymization

Paths, prompts, and command outputs were anonymized to `/tmp/example-project` and synthetic Makefile output while preserving all JSON field names, nesting, and types emitted by Antigravity CLI 1.5.22.
