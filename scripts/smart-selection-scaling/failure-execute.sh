#!/bin/sh
set -eu
directory=$1
live_pid=$2
test_name=$3
cd "$directory"
export TMPDIR="$directory"
export SMART_FAILURE_CONFIG="$directory/config.json"
export SMART_FAILURE_OUTPUT="$directory"
unset GOMAXPROCS
sh "$directory/monitor.sh" "$directory" "$live_pid" > telemetry.txt &
monitor_pid=$!
test_pid=
cleanup() {
    if [ -n "$test_pid" ]; then
        kill "$test_pid" 2>/dev/null || true
        wait "$test_pid" 2>/dev/null || true
    fi
    touch "$directory/stop-monitor"
    wait "$monitor_pid" || true
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP
printf 'BASELINE %s\n' "$(date +%s)" > phases.txt
sleep 10
printf 'EXPERIMENT %s\n' "$(date +%s)" >> phases.txt
./smart-failure.test -test.run="^$test_name\$" -test.v -test.timeout=20m > experiment.log 2>&1 &
test_pid=$!
printf '%s\n' "$test_pid" > test.pid
wait "$test_pid"
test_pid=
rm "$directory/test.pid"
printf 'RECOVERY %s\n' "$(date +%s)" >> phases.txt
sleep 5
printf 'COMPLETED %s\n' "$(date +%s)" >> phases.txt
sha256sum requests.jsonl episodes.jsonl events.jsonl config.json smart-failure.test > measured.sha256
