#!/usr/bin/env bash
# Lint Japanese prose with textlint, in several processes at once.
#
# Usage: prose-ja.sh < the files, one on each line
#
# textlint reads one file after another in one process, and on all the
# translations that time was the time of `make check` (ADR-0004). This script
# hands the files to PROSE_JA_JOBS processes (default 4), eight files at a
# time, and fails when one of them fails. Each process prints its findings one
# line at a time, so the lines of two processes do not mix.
set -euo pipefail

if [ "${1:-}" = --batch ]; then
  shift
  code=0
  out=$(textlint --format unix "$@") || code=$?
  if [ -n "$out" ]; then
    while IFS= read -r line; do printf '%s\n' "$line"; done <<< "$out"
  fi
  exit "$code"
fi

xargs -r -P "${PROSE_JA_JOBS:-4}" -n 8 "$0" --batch
