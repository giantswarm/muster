#!/bin/sh
# Check every configuration of LeaderFence, one at a time, and compare the
# verdict with the expected one. Exit status 0 when all verdicts match.
#
# A watchdog stops a check that uses more than MAX_RSS_MB of memory or runs
# longer than MAX_SECONDS (macOS ignores ulimit -v).
#
# Usage: ./run.sh [path-to-everystate]
# ONLY=<config> runs one configuration.
#
# Give the NATIVE binary (node_modules/everystate/native/<os-arch>/everystate),
# not the npm wrapper in node_modules/.bin: the wrapper starts node, which
# starts the binary, so the watchdog would watch and stop the wrapper only.
ES=${1:-everystate}
if head -c 2 "$ES" 2>/dev/null | grep -q "#!"; then
  echo "$ES is a script wrapper; give the native everystate binary" >&2; exit 2
fi
WORKERS=${WORKERS:-2}
MAX_RSS_MB=${MAX_RSS_MB:-3000}
MAX_SECONDS=${MAX_SECONDS:-600}
cd "$(dirname "$0")"
fail=0

check() { # config expected-exit
  if [ -n "$ONLY" ] && [ "$ONLY" != "$1" ]; then return; fi
  "$ES" -workers "$WORKERS" -config "$1.cfg" LeaderFence.tla > "$1.out" 2>&1 &
  pid=$!
  waited=0
  while kill -0 "$pid" 2>/dev/null; do
    rss=$(ps -o rss= -p "$pid" 2>/dev/null | tr -d ' ')
    if [ -n "$rss" ] && [ "$rss" -gt $((MAX_RSS_MB * 1024)) ]; then
      kill "$pid"; echo "STOP  $1: memory above ${MAX_RSS_MB} MB"; fail=1; wait "$pid" 2>/dev/null; return
    fi
    if [ "$waited" -ge "$MAX_SECONDS" ]; then
      kill "$pid"; echo "STOP  $1: longer than ${MAX_SECONDS} s"; fail=1; wait "$pid" 2>/dev/null; return
    fi
    sleep 1; waited=$((waited + 1))
  done
  wait "$pid"; got=$?
  if [ "$got" = "$2" ]; then echo "ok    $1 (exit $got, ${waited} s)"
  else echo "WRONG $1: exit $got, expected $2 (see $1.out)"; fail=1; fi
}

check LeaderFence 0
check LeaderFenceCrashOrder 0
check LeaderFenceSlowCall 12
check LeaderFenceReleaseOrder 12
check LeaderFenceWideWindow 12
exit $fail
