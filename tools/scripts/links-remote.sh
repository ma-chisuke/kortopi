#!/usr/bin/env bash
# Check every link of the given Markdown files, the links that leave the
# repository included, and ask once more, after a wait, for the links that
# failed. A site can answer an error once for a page that exists, so a link
# fails the check only when it fails both times (ADR-0073).
#
# Usage: links-remote.sh <file>...
#   LINKS_REMOTE_WAIT   seconds between the two runs (default 30)
#
# lychee asks again by itself (max_retries in lychee.toml) only after a
# timeout, a connection that was reset or cut off, or a status of 429. It does
# not after another status, such as 404 or 503, or after a broken pipe, so the
# second run here is needed.
#
# The second run asks only for the links that failed. lychee keeps the answers
# of a run in its cache when --cache is given, and it writes and reads only the
# links that passed: the second run takes those from the cache, asks the sites
# for the others, and reports from the files, as the first run did.
#
# lychee keeps its cache in the file .lycheecache in the current directory, and
# has no option for another path; .gitignore lists it. The file lives only from
# the first run to the end of this script: it is removed before the first run,
# so that a file left behind by a run that was killed cannot pass a link, and
# when this script ends. Two runs at once in one checkout share it: one can
# take the passes that the other got shortly before, or ask every site again
# after the other removed it.
set -uo pipefail

wait_seconds=${LINKS_REMOTE_WAIT:-30}
case "$wait_seconds" in
  '' | *[!0-9]*)
    echo "links-remote.sh: LINKS_REMOTE_WAIT is '$wait_seconds'; give a number of seconds." >&2
    exit 2
    ;;
esac

cache=.lycheecache
first=$(mktemp "${TMPDIR:-/tmp}/links-remote.XXXXXX") || exit 2
cleanup() {
  rm -f "$cache" "$first"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

check() {
  lychee --cache --include-fragments --no-progress --format compact "$@"
}

rm -f "$cache"
check "$@" 2>&1 | tee "$first"
code=${PIPESTATUS[0]}
# lychee exits with 2 when a link failed. Any other status, a pass or an error
# of lychee itself such as a bad configuration, is the result.
if [ "$code" -ne 2 ]; then
  exit "$code"
fi

echo "lint-links-remote: the links above failed. Asking for them again in ${wait_seconds}s; the links that passed come from the cache of the first run (ADR-0073)."
sleep "$wait_seconds"
check "$@"
code=$?
if [ "$code" -ne 0 ]; then
  exit "$code"
fi

echo "lint-links-remote: every link that failed above passed when asked for again."
# A check that passes shows nothing but its line, so the links that failed
# once go into its note (tools/scripts/task.sh): the lines of the first report
# that name a file or a link, which start with "[", or the whole report if no
# line does.
if [ -n "${CHECK_NOTE:-}" ]; then
  {
    echo "lint-links-remote: these links failed, and passed when asked for again ${wait_seconds}s later (ADR-0073):"
    grep '^\[' "$first" || cat "$first"
  } > "$CHECK_NOTE"
fi
