#!/bin/sh
# Connects Claude Code to phei and waits for the team's tasks.
#   PHEI_URL, PHEI_TOKEN     where phei runs and the token of the human the agents work for
#   PHEI_WORKER_TEAM         the team to work for, by name or id
#   WORKER_NAME              this worker's name (default: the container's host name)
#   WORKER_COMMAND           the agent to run per task (the task is appended)
#   CLAUDE_CODE_OAUTH_TOKEN  (from `claude setup-token`) or ANTHROPIC_API_KEY
set -eu
: "${PHEI_URL:?set PHEI_URL}" "${PHEI_TOKEN:?set PHEI_TOKEN}" "${PHEI_WORKER_TEAM:?set PHEI_WORKER_TEAM}"
claude mcp remove --scope user phei >/dev/null 2>&1 || true
claude mcp add --scope user --transport http phei "$PHEI_URL/mcp" --header "Authorization: Bearer $PHEI_TOKEN" >/dev/null
exec phei team worker --url "$PHEI_URL" --team "$PHEI_WORKER_TEAM" --name "${WORKER_NAME:-$(hostname)}" --dir /work \
  --command "${WORKER_COMMAND:-claude -p --output-format json --permission-mode bypassPermissions}"
