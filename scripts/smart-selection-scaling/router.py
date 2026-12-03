#!/usr/bin/env python3
"""Cross-build the pinned Smart experiment and run it on the authorized router.

The live service stays running. Only a new mktemp directory is written remotely.
"""

import argparse
import datetime
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys

sys.dont_write_bytecode = True
import run as shared


HERE = Path(__file__).resolve().parent
ROOT = shared.ROOT
SSH_OPTIONS = ["-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "-o", "LogLevel=ERROR"]


def ssh(target, command):
    return subprocess.check_output(["ssh", *SSH_OPTIONS, target, command], text=True).strip()


def inspect(target):
    commands = {
        "model": "tr -d '\\000' < /proc/device-tree/model",
        "cpuinfo": "cat /proc/cpuinfo", "kernel": "uname -a",
        "os_release": "cat /etc/os-release", "online_cpus": "cat /sys/devices/system/cpu/online",
        "memory": "awk '/^(MemTotal|MemAvailable|SwapTotal|SwapFree):/ {print}' /proc/meminfo",
        "load": "cat /proc/loadavg", "uptime": "cat /proc/uptime",
        "boot_id": "cat /proc/sys/kernel/random/boot_id",
        "frequency_policy": "for dir in /sys/devices/system/cpu/cpufreq/policy*; do for key in affected_cpus scaling_governor scaling_cur_freq cpuinfo_max_freq; do path=$dir/$key; if [ -f \"$path\" ]; then printf '%s=' \"$path\"; cat \"$path\"; fi; done; done",
        "live_identity": "pid=$(pidof lc-mihomo-smart)\nprintf 'pid=%s\\n' \"$pid\"\nawk '{print \"start_ticks=\" $22}' /proc/$pid/stat\nreadlink /proc/$pid/exe\nsha256sum /proc/$pid/exe /root/localclash/.runtime/mihomo/config.yaml\n/root/localclash/bin/linux-arm64/lc-mihomo-smart -v",
        "live_resources": "pid=$(pidof lc-mihomo-smart)\nawk '/^(Name|Pid|Threads|VmRSS|VmHWM|Cpus_allowed_list):/ {print}' /proc/$pid/status\ntr '\\000' '\\n' < /proc/$pid/environ | awk '/^(GOMAXPROCS|GOGC|GOMEMLIMIT|GODEBUG)=/ {print}'\ncat /proc/$pid/cgroup",
    }
    return {key: ssh(target, command) for key, command in commands.items()}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ssh-target", default="root@192.168.6.1")
    parser.add_argument("--maintenance-repo", type=Path, default=ROOT.parent / "mihomo-smart-maintenance")
    parser.add_argument("--output", type=Path)
    parser.add_argument("--sizes", type=int, nargs="+", default=[50, 200, 500, 1000, 2000, 2377, 4000])
    parser.add_argument("--rounds", type=int, default=7)
    parser.add_argument("--samples", type=int, default=200)
    parser.add_argument("--wire-samples", type=int, default=20)
    parser.add_argument("--parallelism", nargs="+", default=["auto", "1"])
    args = parser.parse_args()
    if min(args.sizes) < 10 or min(args.rounds, args.samples, args.wire_samples) < 1:
        parser.error("sizes must accommodate Smart's 10 candidates; measurement counts must be positive")
    if any(value != "auto" and (not value.isdecimal() or int(value) < 1) for value in args.parallelism):
        parser.error("parallelism must be auto or a positive GOMAXPROCS")
    stamp = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    output = (args.output or ROOT / ".runtime/smart-selection-scaling" / ("router-" + stamp)).resolve()
    output.mkdir(parents=True, exist_ok=False)
    maintenance = args.maintenance_repo.resolve()
    env = os.environ.copy()
    before = inspect(args.ssh_target)
    (output / "router-before.json").write_text(json.dumps(before, indent=2) + "\n")
    if "aarch64" not in before["kernel"]:
        raise RuntimeError("this experiment targets the observed arm64 router")
    live_pid = before["live_identity"].splitlines()[0].removeprefix("pid=")
    template = ROOT / "policy-templates/localclash-default.d/00-region-exits.json"
    rules = json.loads(template.read_text())["config"]["proxy_groups"]["⚡ 自动选择"]["smart_priority"]
    parts = []
    for rule in rules:
        encoded = rule["pattern"].replace("\\", "\\\\").replace(":", "\\:")
        parts.append(f'{encoded}:{rule["factor"]}')
    config = {"sizes": args.sizes, "rounds": args.rounds, "samples": args.samples,
              "wire_samples": args.wire_samples, "seed": 20261203, "priority": ";".join(parts)}
    (output / "config.json").write_text(json.dumps(config, indent=2, ensure_ascii=False) + "\n")
    provenance = {
        "started_at": stamp, "ssh_target": args.ssh_target, "parallelism": args.parallelism,
        "localclash_commit": shared.capture(["git", "rev-parse", "HEAD"], ROOT),
        "localclash_status": shared.capture(["git", "status", "--short"], ROOT),
        "maintenance_commit": shared.capture(["git", "rev-parse", "HEAD"], maintenance),
        "maintenance_status": shared.capture(["git", "status", "--short"], maintenance),
        "manifest_sha256": shared.sha256(maintenance / "Patches/manifest.sha256"),
        "lock_sha256": shared.sha256(maintenance / "Upstream.lock.json"),
        "policy_sha256": shared.sha256(template),
        "input_sha256": {name: shared.sha256(HERE / name) for name in ["router.py", "router-monitor.sh", "router-execute.sh", "experiment_test.go.txt", "run.py"]},
        "scope": "native controlled scaling on production router hardware with live workload; not a router functional acceptance",
    }
    (output / "provenance.json").write_text(json.dumps(provenance, indent=2) + "\n")
    shared.execute([sys.executable, maintenance / "Scripts/maintain.py", "replay", "--output", output / "replay"], maintenance, env, output / "replay.log")
    # Use the distribution's checksum-locked MetaCubeX SDK, matching the live core.
    shared.execute([sys.executable, maintenance / "Scripts/distribute.py", "tool", "--kind", "go", "--key", "1.26-darwin-arm64", "--output", output / "tools"], maintenance, env, output / "tool.log")
    tool = output / "tools/go-1.26-darwin-arm64/go/bin/go"
    provenance["tool"] = json.loads((output / "tools/go-1.26-darwin-arm64/tool.json").read_text())
    provenance["go_version"] = shared.capture([str(tool), "version"], ROOT)
    version = provenance["go_version"].split()[2]
    if version not in before["live_identity"]:
        raise RuntimeError(f"toolchain {version} differs from the observed running core")
    replay = json.loads((output / "replay/report.json").read_text())
    expected_version = f"smart-u{replay['commit'][:12]}-p{replay['manifest_sha256'][:12]}"
    if expected_version not in before["live_identity"]:
        raise RuntimeError(f"source {expected_version} differs from the observed running core")
    provenance["replayed_source"] = replay
    source = output / "replay/run-1/source"
    (source / "adapter/outboundgroup/smart_scaling_experiment_test.go").write_bytes((HERE / "experiment_test.go.txt").read_bytes())
    build_env = env | {"GOOS": "linux", "GOARCH": "arm64", "CGO_ENABLED": "0", "GOTOOLCHAIN": "local"}
    shared.execute([tool, "test", "-buildvcs=false", "-trimpath", "-tags=with_gvisor", "-c", "-o", output / "smart-scaling.test", "./adapter/outboundgroup"], source, build_env, output / "build.log")
    provenance["test_binary_sha256"] = shared.sha256(output / "smart-scaling.test")
    provenance["build_environment"] = {key: build_env[key] for key in ["GOOS", "GOARCH", "CGO_ENABLED", "GOTOOLCHAIN"]}
    (output / "provenance.json").write_text(json.dumps(provenance, indent=2) + "\n")
    for parallelism in args.parallelism:
        run_output = output / ("native-" + parallelism)
        run_output.mkdir()
        remote = ssh(args.ssh_target, "mktemp -d /tmp/localclash-smart-scaling.XXXXXX")
        if not remote.startswith("/tmp/localclash-smart-scaling.") or "/" in remote.removeprefix("/tmp/"):
            raise RuntimeError(f"unexpected mktemp path: {remote}")
        (run_output / "remote-directory.txt").write_text(remote + "\n")
        (run_output / "config.json").write_bytes((output / "config.json").read_bytes())
        uploads = [(output / "smart-scaling.test", "smart-scaling.test"), (output / "config.json", "config.json"),
                   (HERE / "router-monitor.sh", "monitor.sh"), (HERE / "router-execute.sh", "execute.sh")]
        for local, name in uploads:
            shared.execute(["scp", "-O", *SSH_OPTIONS, local, args.ssh_target + ":" + remote + "/" + name], ROOT, env, run_output / ("upload-" + name + ".log"))
        remote_sha = ssh(args.ssh_target, "sha256sum " + shlex.quote(remote + "/smart-scaling.test")).split()[0]
        if remote_sha != provenance["test_binary_sha256"]:
            raise RuntimeError("uploaded test binary checksum mismatch")
        ssh(args.ssh_target, "chmod 0700 " + shlex.quote(remote + "/smart-scaling.test"))
        command = shlex.join(["sh", remote + "/execute.sh", remote, live_pid, parallelism])
        shared.execute(["ssh", *SSH_OPTIONS, args.ssh_target, command], ROOT, env, run_output / "ssh.log")
        for name in ["samples.jsonl", "experiment.log", "benchmarks.log", "profile.log", "cold-4000.cpu.pprof", "telemetry.txt", "phases.txt", "measured.sha256"]:
            shared.execute(["scp", "-O", *SSH_OPTIONS, args.ssh_target + ":" + remote + "/" + name, run_output / name], ROOT, env, run_output / ("download-" + name + ".log"))
        for line in (run_output / "measured.sha256").read_text().splitlines():
            digest, name = line.split()
            if name == "smart-scaling.test":
                actual = provenance["test_binary_sha256"]
            else:
                actual = shared.sha256(run_output / name)
            if actual != digest:
                raise RuntimeError(f"downloaded artifact checksum mismatch: {name}")
        shared.summarize(run_output)
        shared.execute([tool, "tool", "pprof", "-top", "-nodecount=30", output / "smart-scaling.test", run_output / "cold-4000.cpu.pprof"], source, env, run_output / "profile-top.txt")
        after = inspect(args.ssh_target)
        (run_output / "router-after.json").write_text(json.dumps(after, indent=2) + "\n")
        if after["live_identity"] != before["live_identity"] or after["boot_id"] != before["boot_id"]:
            raise RuntimeError("live process/version/config identity changed during measurement; inspect preserved evidence")
        # Remove only this mktemp directory, after downloading and checking evidence.
        ssh(args.ssh_target, "rm -r " + shlex.quote(remote))
        (run_output / "completed.json").write_text(json.dumps({"status": "completed", "remote_directory_removed": True}) + "\n")
        print("Native run completed:", run_output, flush=True)
    (output / "completed.json").write_text(json.dumps({"status": "completed", "finished_at": datetime.datetime.now(datetime.timezone.utc).isoformat()}) + "\n")
    print("Router evidence:", output, flush=True)


if __name__ == "__main__":
    main()
