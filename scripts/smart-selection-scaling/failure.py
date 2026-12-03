#!/usr/bin/env python3
"""Run persistent controlled failures on the real router without changing its service."""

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
import router

ROOT, HERE = shared.ROOT, Path(__file__).resolve().parent


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ssh-target", default="root@192.168.6.1")
    parser.add_argument("--output", type=Path)
    parser.add_argument("--rounds", type=int, default=3)
    parser.add_argument("--requests", type=int, default=20)
    parser.add_argument("--deadline-ms", type=int, default=500)
    parser.add_argument("--diagnostic", action="store_true", help="Run explicitly labelled test-only state interventions; never changes the live core")
    args = parser.parse_args()
    stamp = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    output = (args.output or ROOT / ".runtime/smart-selection-scaling" / ("failures-" + stamp)).resolve()
    output.mkdir(parents=True, exist_ok=False)
    maintenance = ROOT.parent / "mihomo-smart-maintenance"
    env = os.environ.copy()
    before = router.inspect(args.ssh_target)
    (output / "router-before.json").write_text(json.dumps(before, indent=2) + "\n")
    live_pid = before["live_identity"].splitlines()[0].removeprefix("pid=")
    policy = ROOT / "policy-templates/localclash-default.d/00-region-exits.json"
    rules = json.loads(policy.read_text())["config"]["proxy_groups"]["⚡ 自动选择"]["smart_priority"]
    parts = []
    for rule in rules:
        encoded = rule["pattern"].replace("\\", "\\\\").replace(":", "\\:")
        parts.append(f'{encoded}:{rule["factor"]}')
    config = {"sizes": [50, 2377], "rounds": args.rounds, "requests": args.requests, "burst": 16,
              "waves": 3, "deadline_ms": args.deadline_ms, "retry_ms": 100, "priority": ";".join(parts)}
    (output / "config.json").write_text(json.dumps(config, indent=2, ensure_ascii=False) + "\n")
    inputs = ["failure.py", "failure_test.go.txt", "failure-execute.sh", "router.py", "router-monitor.sh", "run.py"]
    test_name = "TestSmartFailureDiagnosticControls" if args.diagnostic else "TestSmartFailureAmplification"
    meta = {"started_at": stamp, "selected_test":test_name,"diagnostic":args.diagnostic,"input_sha256": {name: shared.sha256(HERE / name) for name in inputs},
            "localclash_commit": shared.capture(["git", "rev-parse", "HEAD"], ROOT),
            "maintenance_commit": shared.capture(["git", "rev-parse", "HEAD"], maintenance),
            "policy_sha256": shared.sha256(policy), "scope": "isolated native Smart failure amplification; no live routing changes"}
    (output / "inputs").mkdir()
    for name in inputs:
        (output / "inputs" / name).write_bytes((HERE / name).read_bytes())
    shared.execute([sys.executable, maintenance / "Scripts/maintain.py", "replay", "--output", output / "replay"], maintenance, env, output / "replay.log")
    shared.execute([sys.executable, maintenance / "Scripts/distribute.py", "tool", "--kind", "go", "--key", "1.26-darwin-arm64", "--output", output / "tools"], maintenance, env, output / "tool.log")
    tool = output / "tools/go-1.26-darwin-arm64/go/bin/go"
    meta["tool"] = json.loads((output / "tools/go-1.26-darwin-arm64/tool.json").read_text())
    meta["go_version"] = shared.capture([str(tool), "version"], ROOT)
    replay = json.loads((output / "replay/report.json").read_text())
    meta["replayed_source"] = replay
    expected = f"smart-u{replay['commit'][:12]}-p{replay['manifest_sha256'][:12]}"
    if expected not in before["live_identity"] or meta["go_version"].split()[2] not in before["live_identity"]:
        raise RuntimeError("test source/toolchain differs from running Smart")
    source = output / "replay/run-1/source"
    (source / "adapter/outboundgroup/smart_failure_experiment_test.go").write_bytes((HERE / "failure_test.go.txt").read_bytes())
    build_env = env | {"GOOS": "linux", "GOARCH": "arm64", "CGO_ENABLED": "0", "GOTOOLCHAIN": "local"}
    shared.execute([tool, "test", "-buildvcs=false", "-trimpath", "-tags=with_gvisor", "-c", "-o", output / "smart-failure.test", "./adapter/outboundgroup"], source, build_env, output / "build.log")
    meta["binary_sha256"] = shared.sha256(output / "smart-failure.test")
    (output / "provenance.json").write_text(json.dumps(meta, indent=2) + "\n")
    remote = router.ssh(args.ssh_target, "mktemp -d /tmp/localclash-smart-failures.XXXXXX")
    if not remote.startswith("/tmp/localclash-smart-failures.") or "/" in remote.removeprefix("/tmp/"):
        raise RuntimeError("unexpected remote mktemp path")
    (output / "remote-directory.txt").write_text(remote + "\n")
    for local, name in [(output / "smart-failure.test", "smart-failure.test"), (output / "config.json", "config.json"),
                        (HERE / "router-monitor.sh", "monitor.sh"), (HERE / "failure-execute.sh", "execute.sh")]:
        shared.execute(["scp", "-O", *router.SSH_OPTIONS, local, args.ssh_target + ":" + remote + "/" + name], ROOT, env, output / ("upload-" + name + ".log"))
    if router.ssh(args.ssh_target, "sha256sum " + shlex.quote(remote + "/smart-failure.test")).split()[0] != meta["binary_sha256"]:
        raise RuntimeError("uploaded binary checksum mismatch")
    router.ssh(args.ssh_target, "chmod 0700 " + shlex.quote(remote + "/smart-failure.test"))
    command = shlex.join(["sh", remote + "/execute.sh", remote, live_pid,test_name])
    try:
        shared.execute(["ssh", *router.SSH_OPTIONS, args.ssh_target, command], ROOT, env, output / "ssh.log")
    finally:
        for name in ["requests.jsonl", "episodes.jsonl", "events.jsonl", "experiment.log", "telemetry.txt", "phases.txt", "measured.sha256"]:
            if router.ssh(args.ssh_target, "if test -f " + shlex.quote(remote + "/" + name) + "; then printf present; fi") == "present":
                shared.execute(["scp", "-O", *router.SSH_OPTIONS, args.ssh_target + ":" + remote + "/" + name, output / name], ROOT, env, output / ("download-" + name + ".log"))
    for line in (output / "measured.sha256").read_text().splitlines():
        digest, name = line.split()
        if digest != shared.sha256(output / name):
            raise RuntimeError(f"downloaded checksum mismatch: {name}")
    after = router.inspect(args.ssh_target)
    (output / "router-after.json").write_text(json.dumps(after, indent=2) + "\n")
    if before["live_identity"] != after["live_identity"] or before["boot_id"] != after["boot_id"]:
        raise RuntimeError("live identity changed; evidence retained")
    router.ssh(args.ssh_target, "rm -r " + shlex.quote(remote))
    (output / "completed.json").write_text(json.dumps({"status": "completed", "remote_directory_removed": True}) + "\n")
    print("Failure evidence:", output, flush=True)


if __name__ == "__main__":
    main()
