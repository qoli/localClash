#!/bin/sh
# Read-only resource evidence. The first argument is this experiment's temp dir.
set -eu
directory=$1
live_pid=$2
while [ ! -e "$directory/stop-monitor" ]; do
    printf 'SAMPLE %s\n' "$(date +%s)"
    printf 'UPTIME '
    cat /proc/uptime
    printf 'LOAD '
    cat /proc/loadavg
    awk '/^cpu/ {print "CPU " $0}' /proc/stat
    awk '/^(MemAvailable|SwapFree):/ {print "MEM " $0}' /proc/meminfo
    for key in cpu memory io; do
        if [ -f "/proc/pressure/$key" ]; then
            while IFS= read -r line; do printf 'PSI %s %s\n' "$key" "$line"; done < "/proc/pressure/$key"
        fi
    done
    for path in /sys/devices/system/cpu/cpufreq/policy*/scaling_cur_freq /sys/class/thermal/thermal_zone*/temp; do
        if [ -f "$path" ]; then
            read -r value < "$path"
            printf 'SYS %s %s\n' "$path" "$value"
        fi
    done
    if [ -r "/proc/$live_pid/stat" ]; then
        printf 'LIVE_STAT '
        cat "/proc/$live_pid/stat"
        awk '/^(VmRSS|Threads):/ {print "LIVE_MEM " $0}' "/proc/$live_pid/status"
    fi
    if [ -r "$directory/test.pid" ]; then
        read -r test_pid < "$directory/test.pid"
        if [ -r "/proc/$test_pid/stat" ]; then
            printf 'TEST_STAT '
            cat "/proc/$test_pid/stat"
            awk '/^(VmRSS|Threads):/ {print "TEST_MEM " $0}' "/proc/$test_pid/status"
        fi
    fi
    sleep 1
done
