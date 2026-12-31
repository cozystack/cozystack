#!/bin/sh
# Put one prompt to the model and write its reply, or fail. The model runs
# through the Copilot CLI, which is an agent with a shell, file and network
# tools by default: here every tool is taken away, and a session in which one
# was used anyway is thrown out. The reply is not interpreted here; see
# parse-answer.sh.
#
# Usage: ask-model.sh <prompt-file> <reply-file>
# Needs COPILOT_GITHUB_TOKEN in the environment and `copilot` on PATH.
set -eu

if [ "$#" -ne 2 ]; then
  echo "usage: $0 <prompt-file> <reply-file>" >&2
  exit 2
fi
prompt=$(CDPATH='' cd -- "$(dirname -- "$1")" && pwd)/$(basename -- "$1")
reply=$2
rm -f "$reply"

work=$(mktemp -d)
events="$work/events.jsonl"
mkdir "$work/empty"

# --available-tools takes an allowlist, and one that names no real tool leaves
# the model with none (an empty value means "all of them"). The deny rules and
# the disabled MCP servers say the same thing a second and third time, because
# what an unknown name in an allowlist does is not a documented contract.
# An empty directory, so there is no repository, instruction file or history
# for the session to pick up.
(
  cd "$work/empty"
  timeout "${REVIEW_JUDGE_MODEL_TIMEOUT:-240}" copilot \
    --prompt "$(cat "$prompt")" \
    --available-tools no-tools-for-this-session \
    --deny-tool shell --deny-tool write \
    --disable-builtin-mcps \
    --no-custom-instructions \
    --no-ask-user \
    --no-auto-update \
    --secret-env-vars COPILOT_GITHUB_TOKEN \
    --stream off \
    --log-level none \
    --silent \
    --output-format json \
    < /dev/null > "$events" 2> "$work/stderr"
)

# One model call, one message, no tool asked for or run, nothing written.
jq --slurp --exit-status '
  ([.[] | select(.type == "assistant.message")] | length) == 1
  and ([.[] | select(.type == "assistant.message") | .data.toolRequests // [] | length] | add) == 0
  and ([.[] | select(.type | test("^tool\\."))] | length) == 0
  and ([.[] | select(.type == "result")] | length) == 1
  and ([.[] | select(.type == "result")][0] | .exitCode == 0 and ((.usage.codeChanges.filesModified // []) | length) == 0)
' "$events" > /dev/null

[ -z "$(ls -A "$work/empty")" ]

jq --raw-output --join-output 'select(.type == "assistant.message") | .data.content' "$events" > "$reply"
rm -rf "$work"
