#!/bin/sh
set -eu
directory=$1
live_pid=$2
parallelism=$3
cd "$directory"
export TMPDIR="$directory"
export SMART_SCALING_CONFIG="$directory/config.json"
export SMART_SCALING_RAW="$directory/samples.jsonl"
if [ "$parallelism" = auto ]; then
    unset GOMAXPROCS
else
    export GOMAXPROCS="$parallelism"
fi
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
./smart-scaling.test -test.run='^TestSmartScalingExperiment$' -test.v -test.timeout=20m > experiment.log 2>&1 &
test_pid=$!
printf '%s\n' "$test_pid" > test.pid
wait "$test_pid"
test_pid=
rm "$directory/test.pid"
printf 'BENCHMARK %s\n' "$(date +%s)" >> phases.txt
./smart-scaling.test -test.run='^$' -test.bench='^BenchmarkSmartScalingColdPriority$' -test.benchtime=300ms -test.count=5 -test.benchmem > benchmarks.log 2>&1 &
test_pid=$!
printf '%s\n' "$test_pid" > test.pid
wait "$test_pid"
test_pid=
rm "$directory/test.pid"
printf 'PROFILE %s\n' "$(date +%s)" >> phases.txt
./smart-scaling.test -test.run='^$' -test.bench='^BenchmarkSmartScalingColdPriority$/N4000$' -test.benchtime=3s -test.cpuprofile="$directory/cold-4000.cpu.pprof" > profile.log 2>&1 &
test_pid=$!
printf '%s\n' "$test_pid" > test.pid
wait "$test_pid"
test_pid=
rm "$directory/test.pid"
printf 'RECOVERY %s\n' "$(date +%s)" >> phases.txt
sleep 5
printf 'COMPLETED %s\n' "$(date +%s)" >> phases.txt
sha256sum samples.jsonl config.json smart-scaling.test > measured.sha256
