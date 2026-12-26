#!/bin/sh
# Read the model's reply and print it back in canonical form, or fail. The
# reply is accepted only if it is exactly the object the prompt asks for: the
# caller treats any failure here as "dismiss", so every check below can only
# move a decision towards dismissal.
#
# Usage: parse-answer.sh <reply-file>
set -eu

if [ "$#" -ne 1 ]; then
  echo "usage: $0 <reply-file>" >&2
  exit 2
fi

# --slurp reads every JSON value in the file: one object and nothing else
# gives an array of one. Text around the object is not JSON and fails here.
jq --slurp --compact-output --exit-status '
  select(length == 1) | .[0]
  | select(type == "object")
  | select((keys | sort) == ["category", "confidence", "decision", "reason"])
  | select(.decision == "keep" or .decision == "dismiss")
  | select(.confidence == "high" or .confidence == "low")
  | select(.category == "test-only" or .category == "narrow-fix" or .category == "comment-or-docs" or .category == "other")
  | select((.reason | type) == "string")
  | select((.reason | length) >= 1 and (.reason | length) <= 200)
  # Plain words only. The reason is posted in a comment under the name of
  # the bot, and the model wrote it after reading text from the author: no
  # markup, no links, no mentions, nothing that renders as anything but text.
  | select(.reason | test("^[A-Za-z0-9 .,;:()/_+=%\u0027-]+$"))
  | select(.reason | test("https?:|www\\.") | not)
  | {decision, confidence, category, reason}
' "$1"
