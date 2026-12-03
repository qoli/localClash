#!/usr/bin/env python3
"""Measure the product's Smart pool-size hypothesis on pinned, replayed source.

No live subscriptions, runtime, cache.db, branches, or worktrees are used.
"""

import argparse
import datetime
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import random
import statistics
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[2]
HERE = Path(__file__).resolve().parent


def sha256(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def capture(argv, cwd):
    return subprocess.check_output(argv, cwd=cwd, text=True).strip()


def execute(argv, cwd, env, log):
    print("Running:", " ".join(map(str, argv)), flush=True)
    with (log.parent / "commands.jsonl").open("a") as commands:
        commands.write(json.dumps({"argv": list(map(str, argv)), "cwd": str(cwd), "log": log.name}) + "\n")
    with log.open("w") as stream:
        result = subprocess.run(list(map(str, argv)), cwd=cwd, env=env, stdout=stream, stderr=subprocess.STDOUT)
    if result.returncode:
        raise RuntimeError(f"command exited {result.returncode}; original output: {log}")


def quantile(values, q):
    ordered = sorted(values)
    return ordered[max(0, math.ceil(q * len(ordered)) - 1)]


def summarize(output):
    groups = {}
    for line in (output / "samples.jsonl").read_text().splitlines():
        row = json.loads(line)
        groups.setdefault((row["scenario"], row["nodes"]), []).append(row)
    summary = []
    for (scenario, nodes), rows in sorted(groups.items()):
        values = [value for row in rows for value in row["samples_ns"]]
        medians = [statistics.median(row["samples_ns"]) for row in rows]
        summary.append({
            "scenario": scenario, "nodes": nodes, "samples": len(values),
            "p50_us": statistics.median(values) / 1000,
            "p95_us": quantile(values, .95) / 1000,
            "p99_us": quantile(values, .99) / 1000,
            "round_median_min_us": min(medians) / 1000,
            "round_median_max_us": max(medians) / 1000,
            "bytes_per_call_including_cleanup": sum(row["allocated_bytes"] for row in rows) / len(values),
            "allocations_per_call_including_cleanup": sum(row["allocations"] for row in rows) / len(values),
            "selected": sorted({row["selected"] for row in rows}),
            "name_calls": sorted({row["selection_name_calls"] for row in rows}),
            "delay_calls": sorted({row["selection_delay_calls"] for row in rows}),
            "successes": sum(row["successes"] for row in rows),
        })
    (output / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    comparisons = []
    rng = random.Random(20261203)
    for (scenario, nodes), rows in sorted(groups.items()):
        baseline = groups.get((scenario, 50))
        if nodes == 50 or not baseline:
            continue
        base = {row["round"]: statistics.median(row["samples_ns"]) for row in baseline}
        pairs = [(statistics.median(row["samples_ns"]) - base[row["round"]],
                  statistics.median(row["samples_ns"]) / base[row["round"]]) for row in rows]
        # Resample whole randomized rounds, not correlated calls within a round.
        boot = [statistics.mean(rng.choice(pairs)[0] for _ in pairs) / 1000 for _ in range(10000)]
        comparisons.append({
            "scenario": scenario, "nodes": nodes, "baseline_nodes": 50, "rounds": len(pairs),
            "mean_paired_median_delta_us": statistics.mean(p[0] for p in pairs) / 1000,
            "paired_median_delta_95pct_bootstrap_us": [quantile(boot, .025), quantile(boot, .975)],
            "median_paired_ratio": statistics.median(p[1] for p in pairs),
            "rounds_slower_than_baseline": sum(p[0] > 0 for p in pairs),
        })
    (output / "comparisons.json").write_text(json.dumps(comparisons, indent=2) + "\n")
    lines = ["# Smart candidate-count experiment", "", "Synthetic controlled experiment; not router acceptance.", "",
             "| Scenario | Nodes | Samples | p50 (µs) | p95 (µs) | p99 (µs) | Candidates |", "|---|---:|---:|---:|---:|---:|---:|"]
    for row in summary:
        lines.append(f'| {row["scenario"]} | {row["nodes"]} | {row["samples"]} | {row["p50_us"]:.2f} | {row["p95_us"]:.2f} | {row["p99_us"]:.2f} | {row["selected"]} |')
    (output / "results.md").write_text("\n".join(lines) + "\n")
    print("Results:", output / "results.md", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--maintenance-repo", type=Path, default=ROOT.parent / "mihomo-smart-maintenance")
    parser.add_argument("--output", type=Path)
    parser.add_argument("--sizes", type=int, nargs="+", default=[50, 200, 500, 1000, 2000, 4000])
    parser.add_argument("--rounds", type=int, default=7)
    parser.add_argument("--samples", type=int, default=200)
    parser.add_argument("--wire-samples", type=int, default=20)
    parser.add_argument("--seed", type=int, default=20261203)
    parser.add_argument("--gomaxprocs", type=int, default=1)
    args = parser.parse_args()
    if min(args.sizes) < 10 or min(args.rounds, args.samples, args.wire_samples, args.gomaxprocs) < 1:
        parser.error("sizes must accommodate Smart's 10 candidates; measurement counts must be positive")
    stamp = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    output = (args.output or ROOT / ".runtime" / "smart-selection-scaling" / stamp).resolve()
    output.mkdir(parents=True, exist_ok=False)
    maintenance = args.maintenance_repo.resolve()
    template = ROOT / "policy-templates/localclash-default.d/00-region-exits.json"
    policy = json.loads(template.read_text())["config"]["proxy_groups"]["⚡ 自动选择"]["smart_priority"]
    # Match internal/smartpolicy.Compile's parser escaping.
    priority_parts = []
    for rule in policy:
        encoded = rule["pattern"].replace("\\", "\\\\").replace(":", "\\:")
        priority_parts.append(f'{encoded}:{rule["factor"]}')
    priority = ";".join(priority_parts)
    config = {"sizes": args.sizes, "rounds": args.rounds, "samples": args.samples,
              "wire_samples": args.wire_samples, "seed": args.seed, "priority": priority}
    (output / "config.json").write_text(json.dumps(config, indent=2, ensure_ascii=False) + "\n")
    env = os.environ.copy()
    env.update(GOMAXPROCS=str(args.gomaxprocs), SMART_SCALING_CONFIG=str(output / "config.json"),
               SMART_SCALING_RAW=str(output / "samples.jsonl"))
    provenance = {
        "started_at": stamp, "platform": platform.platform(), "machine": platform.machine(),
        "python": sys.version, "go": capture(["go", "version"], ROOT), "gomaxprocs": args.gomaxprocs,
        "go_env": json.loads(capture(["go", "env", "-json", "GOOS", "GOARCH", "GOVERSION", "GOTOOLCHAIN", "GOFLAGS", "CGO_ENABLED", "GOEXPERIMENT"], ROOT)),
        "gc_env": {key: env.get(key, "<default>") for key in ["GOGC", "GOMEMLIMIT", "GODEBUG"]},
        "localclash_commit": capture(["git", "rev-parse", "HEAD"], ROOT),
        "localclash_initial_status": capture(["git", "status", "--short"], ROOT),
        "maintenance_commit": capture(["git", "rev-parse", "HEAD"], maintenance),
        "maintenance_status": capture(["git", "status", "--short"], maintenance),
        "lock_sha256": sha256(maintenance / "Upstream.lock.json"),
        "manifest_sha256": sha256(maintenance / "Patches/manifest.sha256"),
        "experiment_sha256": sha256(HERE / "experiment_test.go.txt"),
        "runner_sha256": sha256(Path(__file__).resolve()), "policy_sha256": sha256(template),
        "scope": "synthetic selection and loopback CONNECT scaling; no product/router acceptance",
    }
    if sys.platform == "darwin":
        provenance["cpu"] = capture(["sysctl", "-n", "machdep.cpu.brand_string"], ROOT)
    (output / "provenance.json").write_text(json.dumps(provenance, indent=2) + "\n")
    execute([sys.executable, maintenance / "Scripts/maintain.py", "replay", "--output", output / "replay"], maintenance, env, output / "replay.log")
    source = output / "replay/run-1/source"
    injected = source / "adapter/outboundgroup/smart_scaling_experiment_test.go"
    injected.write_bytes((HERE / "experiment_test.go.txt").read_bytes())
    execute(["go", "test", "-buildvcs=false", "-c", "-o", output / "smart-scaling.test", "./adapter/outboundgroup"], source, env, output / "build.log")
    provenance["test_binary_sha256"] = sha256(output / "smart-scaling.test")
    provenance["replayed_source"] = json.loads((output / "replay/report.json").read_text())
    (output / "provenance.json").write_text(json.dumps(provenance, indent=2) + "\n")
    execute([output / "smart-scaling.test", "-test.run=^TestSmartScalingExperiment$", "-test.v", "-test.timeout=15m"], source, env, output / "experiment.log")
    summarize(output)
    execute([output / "smart-scaling.test", "-test.run=^$", "-test.bench=^BenchmarkSmartScalingColdPriority$", "-test.benchtime=300ms", "-test.count=5", "-test.benchmem"], source, env, output / "benchmarks.log")
    execute([output / "smart-scaling.test", "-test.run=^$", "-test.bench=^BenchmarkSmartScalingColdPriority$/N4000$", "-test.benchtime=3s", f"-test.cpuprofile={output / 'cold-4000.cpu.pprof'}"], source, env, output / "profile.log")
    execute(["go", "tool", "pprof", "-top", "-nodecount=30", output / "smart-scaling.test", output / "cold-4000.cpu.pprof"], source, env, output / "profile-top.txt")
    (output / "completed.json").write_text(json.dumps({"status": "completed", "finished_at": datetime.datetime.now(datetime.timezone.utc).isoformat()}) + "\n")
    print("Evidence:", output, flush=True)


if __name__ == "__main__":
    main()
