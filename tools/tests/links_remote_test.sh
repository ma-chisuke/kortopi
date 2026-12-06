#!/usr/bin/env bash
# Tests for tools/scripts/links-remote.sh, the script behind lint-links-remote
# (ADR-0073): a link that fails once and then passes does not fail the check,
# a link that fails both times does, the second run asks only for the links
# that failed, and a cache left behind passes no link. The links point to a
# server on 127.0.0.1 that this test starts with the pinned Python, so no
# request leaves the machine. Each case runs in a directory of its own, where
# no lychee.toml excludes the address of the server.
#
# Usage: links_remote_test.sh
set -uo pipefail

cd "$(git rev-parse --show-toplevel)" || exit 2
script="$PWD/tools/scripts/links-remote.sh"
failed=0
cases=0
export NO_COLOR=1
unset CHECK_NOTE LINKS_REMOTE_WAIT

work_tmp=$(mktemp -d "${TMPDIR:-/tmp}/links-remote-test.XXXXXX") || exit 2
work=$(cd "$work_tmp" && pwd -P) || exit 2
server=
cleanup() {
  if [ -n "$server" ]; then
    kill "$server" 2> /dev/null
    wait "$server" 2> /dev/null
  fi
  rm -rf "$work"
}
trap cleanup EXIT

# The server writes the path of each request to requests.log, and answers by
# the first part of the path: /once/ with 404 the first time and 200 after,
# /flip/ with 200 the first time and 404 after, /dead/ always with 404, and
# anything else with 200.
cat > "$work/server.py" << 'EOF'
import http.server
import os
import sys

port_file, log_file = sys.argv[1], sys.argv[2]
asked = set()


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with open(log_file, "a") as log:
            log.write(self.path + "\n")
        first = self.path not in asked
        asked.add(self.path)
        if self.path.startswith("/dead/"):
            code = 404
        elif self.path.startswith("/once/"):
            code = 404 if first else 200
        elif self.path.startswith("/flip/"):
            code = 200 if first else 404
        else:
            code = 200
        body = b"<!DOCTYPE html><title>page</title>\n"
        self.send_response(code)
        self.send_header("Content-Type", "text/html")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
with open(port_file + ".tmp", "w") as f:
    f.write(str(server.server_address[1]))
os.rename(port_file + ".tmp", port_file)
server.serve_forever()
EOF
: > "$work/requests.log"
python3 "$work/server.py" "$work/port" "$work/requests.log" &
server=$!
tries=0
until [ -s "$work/port" ]; do
  tries=$((tries + 1))
  if [ "$tries" -gt 200 ] || ! kill -0 "$server" 2> /dev/null; then
    echo "tools/tests/links_remote_test.sh:1: [links-remote/test] the server on 127.0.0.1 did not start"
    exit 1
  fi
  sleep 0.05
done
base="http://127.0.0.1:$(cat "$work/port")"

report() { # <what went wrong>
  failed=$((failed + 1))
  echo "tools/scripts/links-remote.sh:1: [links-remote/test] $1"
}

# A directory for the case, with links.md, which links to the given paths of
# the server.
setup() { # <case> <path>...
  dir="$work/$1"
  shift
  mkdir -p "$dir"
  {
    printf '# Links\n\n'
    for path in "$@"; do
      printf -- '- <%s%s>\n' "$base" "$path"
    done
  } > "$dir/links.md"
}

# Run the script in the directory of the case, with a wait of 1 second and a
# note in the directory, as tools/scripts/task.sh gives it one.
check() { # <case> [<file>]
  cases=$((cases + 1))
  (cd "$dir" && CHECK_NOTE="$dir/note" LINKS_REMOTE_WAIT=1 "$script" "${2:-links.md}") > "$dir/out" 2>&1
  status=$?
  what="the case '$1'"
}

expect_status() { # <pass|fail>
  local got=pass
  if [ "$status" -ne 0 ]; then got=fail; fi
  if [ "$got" != "$1" ]; then
    report "in $what, the script exited with $status, and the test wants it to $1; its output: $(tr '\n' ' ' < "$dir/out")"
  fi
}

expect_asked() { # <path> <times>
  local got
  got=$(grep -cxF -- "$1" "$work/requests.log")
  if [ "$got" -ne "$2" ]; then
    report "in $what, the server was asked for $1 $got times, and the test wants $2"
  fi
}

expect_output() { # <text>
  grep -qF -- "$1" "$dir/out" || report "in $what, the output does not name '$1'"
}

expect_no_output() { # <text>
  if grep -qF -- "$1" "$dir/out"; then
    report "in $what, the output names '$1'"
  fi
}

# The report of the second run: the lines after the one that announces it.
expect_second_report() { # <text>
  sed -n '/Asking for them again/,$p' "$dir/out" | grep -qF -- "$1" \
    || report "in $what, the report of the second run does not name '$1'"
}

expect_note() { # <text>, or nothing for no note
  if [ $# -eq 0 ]; then
    if [ -s "$dir/note" ]; then
      report "in $what, the script wrote a note: $(tr '\n' ' ' < "$dir/note")"
    fi
  elif ! grep -qF -- "$1" "$dir/note" 2> /dev/null; then
    report "in $what, the note does not name '$1'"
  fi
}

expect_no_cache() {
  if [ -e "$dir/.lycheecache" ]; then
    report "in $what, the script left .lycheecache behind"
  fi
}

# Every link passes: one run, no wait, and no note.
setup pass /ok/pass
check pass
expect_status pass
expect_asked /ok/pass 1
expect_no_output 'Asking for them again'
expect_note
expect_no_cache

# A link that fails once passes when it is asked for again, and the note of
# the check names it. The link that passed is not asked for again.
setup once /once/once /ok/once
check once
expect_status pass
expect_asked /once/once 2
expect_asked /ok/once 1
expect_output "$base/once/once"
expect_output 'Asking for them again in 1s'
expect_output 'every link that failed above passed when asked for again'
expect_note "$base/once/once"
expect_note 'passed when asked for again 1s later'
expect_no_cache

# A link that fails both times fails the check, and the report of the second
# run names it as a single run of lychee would. The link that passed is not
# asked for again.
setup dead /dead/dead /ok/dead
check dead
expect_status fail
expect_asked /dead/dead 2
expect_asked /ok/dead 1
expect_second_report "[404] $base/dead/dead"
expect_second_report '[links.md]:'
expect_note
expect_no_cache

# A cache that an earlier run left behind, in which the link passed, passes
# nothing: the link is asked for in both runs and fails.
setup stale /flip/stale
(cd "$dir" && lychee --cache --no-progress links.md) > "$dir/earlier" 2>&1
if [ ! -s "$dir/.lycheecache" ]; then
  report "in the case 'stale', lychee --cache wrote no .lycheecache: $(tr '\n' ' ' < "$dir/earlier")"
fi
check stale
expect_status fail
expect_asked /flip/stale 3
expect_second_report "[404] $base/flip/stale"
expect_no_cache

# An error of lychee itself, here a file that does not exist, fails at once,
# without a second run.
setup error
check error missing.md
expect_status fail
expect_no_output 'Asking for them again'
expect_no_cache

echo "links-remote: $cases cases ran, with $failed findings"
[ "$failed" -eq 0 ]
