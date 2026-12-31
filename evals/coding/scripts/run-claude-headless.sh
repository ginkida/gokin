#!/usr/bin/env sh
set -eu

: "${GOKIN_EVAL_PROMPT:?GOKIN_EVAL_PROMPT is required}"
: "${GOKIN_EVAL_MODEL:?GOKIN_EVAL_MODEL is required}"
bin="${CLAUDE_BIN:-claude}"

unset GOKIN_EVAL_RUNTIME_DIR
exec "$bin" --print --output-format text --model "$GOKIN_EVAL_MODEL" \
  --safe-mode --no-session-persistence --permission-mode acceptEdits --permission-prompts none \
  --strict-mcp-config --mcp-config '{"mcpServers":{}}' \
  --tools 'Bash,Glob,Grep,Read,Edit,Write' \
  --allowedTools 'Bash(go test *)' 'Bash(go build *)' 'Bash(npm test *)' 'Bash(node --test *)' 'Bash(python3 -m unittest *)' \
  --max-turns "${1:-20}" --max-budget-usd "${2:-0.15}" \
  -- "$GOKIN_EVAL_PROMPT"
