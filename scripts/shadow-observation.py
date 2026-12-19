"""Read sorted shadow history JSONL on stdin. Print aggregate evidence only."""
import argparse
import collections
import datetime
import json
import re
import statistics
import sys


def timestamp(value):
    value = re.sub(r"(\.\d{1,6})\d*", lambda m: m[1].ljust(7, "0"), value)
    dt = datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))
    if dt.tzinfo is None:
        raise ValueError("include a UTC offset")
    return dt.timestamp()


def summary(rows, start, end, host):
    trials = collections.defaultdict(dict)
    samples, probes, reservations = {}, {}, set()
    events = collections.Counter()
    last = None
    spans = []
    for row in rows:
        at = timestamp(row["at"])
        if at < start or at >= end or row.get("host", host) != host:
            continue
        event = row["event"]
        events[event] += 1
        if event in ("starting", "gap", "stopped"):
            last = None
        elif event in ("connected", "heartbeat"):
            if last is None or at - last > 100:
                spans.append([at, at])
            else:
                spans[-1][1] = at
            last = at
        if event == "comparison":
            c = row["comparison"]
            samples[c["sample_id"]] = c
        if event in ("reserved", "probe"):
            key = (row["profile"], row["attempt"], row["endpoint_id"])
            if event == "reserved":
                reservations.add(key)
                continue
            probes[key] = row
            t = row.get("trial")
            if t:
                trials[t["sample_id"]][t["second"]] = row

    coverage = {}
    for kind in ("main", "across"):
        counts = collections.Counter()
        for c in samples.values():
            choice = c["prior_recommendations"].get(kind)
            if not choice:
                counts["unknown"] += 1
                continue
            counts["same" if choice["endpoint_id"] == c["actual_endpoint_id"] else "different"] += 1
            if not choice["in_main"]:
                counts["outside"] += 1
        coverage[kind] = counts

    outcomes = collections.Counter()
    deltas, errors = [], []
    for sample, pair in trials.items():
        if len(pair) != 2:
            outcomes["incomplete"] += 1
            continue
        first, second = pair[False], pair[True]
        t = first["trial"]
        c = samples.get(sample)
        forecast = t["forecast"]
        a, b = t["actual_endpoint_id"], forecast["endpoint_id"]
        by_id = {v["endpoint_id"]: v["result"] for v in pair.values()}
        if (not c or c["actual_endpoint_id"] != a or a == b or set(by_id) != {a, b}
                or c["prior_recommendations"].get("across") != forecast
                or timestamp(c["prior_recommendations"]["as_of"]) > timestamp(c["window_start"])
                or timestamp(t["started_at"]) < timestamp(c["window_end"])
                or timestamp(second["at"]) >= timestamp(forecast["expires_at"])):
            outcomes["excluded"] += 1
            continue
        smart, shadow = by_id[a], by_id[b]
        outcomes["paired"] += 1
        if not forecast["in_main"]:
            outcomes["outside_pairs"] += 1
        if shadow["outcome"] == "ok":
            errors.append(abs(forecast["mean_ms"] - shadow["elapsed_ms"]))
        if smart["outcome"] == shadow["outcome"] == "ok":
            delta = smart["elapsed_ms"] - shadow["elapsed_ms"]
            deltas.append(delta)
            outcomes["faster" if delta > 0 else "slower" if delta < 0 else "tie"] += 1
        elif smart["outcome"] == "ok":
            outcomes["smart_only_ok"] += 1
        elif shadow["outcome"] == "ok":
            outcomes["shadow_only_ok"] += 1
        else:
            outcomes["both_failed"] += 1
    lengths = [round(b-a) for a, b in spans]
    results = [v["result"] for v in probes.values()]
    return dict(events=events, observed_seconds=sum(lengths), longest_span_seconds=max(lengths, default=0),
                samples=len(samples), coverage=coverage, predictions=outcomes,
                median_saving_ms=statistics.median(deltas) if deltas else None,
                median_absolute_error_ms=statistics.median(errors) if errors else None,
                uncompleted_reservations=len(reservations - probes.keys()),
                outcomes=collections.Counter(r["outcome"] for r in results),
                tls_bytes=sum(r["tls_bytes"] for r in results),
                trial_tls_bytes=sum(v["result"]["tls_bytes"] for v in probes.values() if v.get("trial")))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--start", type=timestamp, required=True)
    parser.add_argument("--hours", type=float, required=True)
    parser.add_argument("--host", default="github.com")
    args = parser.parse_args()
    print(json.dumps(summary(map(json.loads, sys.stdin), args.start, args.start + args.hours * 3600,
                             args.host), indent=2))
