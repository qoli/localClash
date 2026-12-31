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


def percent(numerator, denominator):
    return round(100 * numerator / denominator, 4) if denominator else None


def score_coverage(snapshots):
    """Weight by candidate slots at active inventory snapshots, not by wall time."""
    totals = collections.Counter()
    by_arm = collections.Counter()
    for c in snapshots:
        if not c["active"]:
            continue
        totals["snapshots"] += 1
        for name in ("eligible", "scored", "main_eligible", "main_scored"):
            totals[name] += c[name]
        by_arm.update(c.get("scored_by_arm", {}))
    return dict(active_snapshots=totals["snapshots"],
                candidate_slots=totals["eligible"], scored_slots=totals["scored"],
                scored_pct=percent(totals["scored"], totals["eligible"]),
                main_pct=percent(totals["main_scored"], totals["main_eligible"]),
                outside_pct=percent(totals["scored"] - totals["main_scored"],
                                    totals["eligible"] - totals["main_eligible"]),
                scored_slots_by_arm=by_arm)


def first_time(first):
    return timestamp(first.get("result", first)["at"])


def confirmation_outcome(first, followups):
    """Distinguish a missing opportunity from a failed network request."""
    if "result" not in first:
        return "first_missing"
    if first["result"]["outcome"] != "ok":
        return "first_failed"
    if not followups:
        return "no_followup"
    followup = followups[-1]
    if "result" not in followup:
        return "followup_missing"
    if followup["result"]["outcome"] != "ok":
        return "followup_failed"
    gap = timestamp(followup["result"]["at"]) - first_time(first)
    return "confirmed" if 200 <= gap < 900 else "invalid_interval"


def arm_outcomes(cohorts, end):
    """A first reservation and its possible confirmation are one experimental unit."""
    completed = successes = interrupted = measured = charged = mature = slots = 0
    outcomes = collections.Counter()
    mature_successes = followed = 0
    scored_exits = set()
    for first, followups in cohorts:
        a = first.get("result")
        completed += bool(a)
        successes += bool(a and a["outcome"] == "ok")
        # Wait the entire freshness window for *all* arms, even known failures.
        # Otherwise fast confirmations near the cutoff inflate conversion.
        start = first_time(first)
        if start + 900 > end:
            continue
        mature += 1
        if a and a["outcome"] == "ok":
            mature_successes += 1
            followed += bool(followups)
        for row in (first, *followups):
            slots += 1
            if "result" in row:
                measured += row["result"]["tls_bytes"]
            else:
                interrupted += 1
            charged += row.get("result", {}).get("tls_bytes", 65536)
        outcome = confirmation_outcome(first, followups)
        outcomes[outcome] += 1
        if outcome == "confirmed":
            scored_exits.add(first["endpoint_id"])
    confirmed = outcomes["confirmed"]
    return dict(assigned=len(cohorts), first_completed=completed, first_successes=successes,
                first_success_pct=percent(successes, len(cohorts)),
                mature=mature, pending=len(cohorts)-mature, confirmed=confirmed,
                mature_first_successes=mature_successes, followed=followed,
                followup_after_success_pct=percent(followed, mature_successes),
                confirmed_after_success_pct=percent(confirmed, mature_successes),
                confirmed_pct=percent(confirmed, mature), distinct_scored_exits=len(scored_exits),
                mature_outcomes=outcomes, mature_reserved_slots=slots,
                confirmed_per_100_slots=percent(confirmed, slots),
                mature_tls_bytes=measured, mature_reserved_without_result=interrupted,
                mature_accounted_bytes=charged,
                confirmed_per_mib=round(confirmed * 2**20 / charged, 3) if charged else None)


def block_outcomes(arms, end):
    # A truncated observation can contain just one side. Never substitute a
    # common probe or an earlier experiment's independent coin toss for it.
    blocks = collections.defaultdict(dict)
    for arm in ("control", "guided"):
        for pair in arms[arm]:
            x = pair[0]["exploration"]
            if "block_started_at" not in x:
                continue
            when = timestamp(x["block_started_at"])
            block = blocks[x["in_main"], when]
            if arm in block or when > timestamp(x["started_at"]):
                raise ValueError("invalid shadow allocation block")
            block[arm] = pair
    if not blocks:
        return {}
    full = [b for b in blocks.values() if len(b) == 2]
    ready = [b for b in full if all(first_time(first) + 900 <= end for first, _ in b.values())]
    # Same aggregate rates can reflect either agreement or opposite outcomes.
    paired, order = collections.Counter(), collections.Counter()
    for b in ready:
        order[min(b, key=lambda arm: timestamp(b[arm][0]["exploration"]["started_at"]))] += 1
        control = confirmation_outcome(*b["control"]) == "confirmed"
        guided = confirmation_outcome(*b["guided"]) == "confirmed"
        if control == guided:
            paired["both" if control else "neither"] += 1
        else:
            paired["control_only" if control else "guided_only"] += 1
    return {"blocks": dict(total=len(blocks), incomplete=len(blocks)-len(full),
                           pending=len(full)-len(ready), mature=len(ready),
                           mature_first_arm=order, mature_confirmations=paired,
                           matched={arm: arm_outcomes([b[arm] for b in ready], end)
                                    for arm in ("control", "guided")})}


def assignment_groups(rows):
    # A policy change can reset attempt numbers. The original assignment time,
    # profile and endpoint identify the cohort even across reconnects.
    cohorts = collections.defaultdict(dict)
    for row in rows:
        x = row["exploration"]
        key = (row["profile"], row["endpoint_id"], x["started_at"], x["first_attempt"])
        attempt = row["attempt"]
        if row["event"] == "reserved":
            if attempt in cohorts[key]:
                raise ValueError("duplicate shadow reservation")
            cohorts[key][attempt] = dict(row)
        elif attempt in cohorts[key]:
            reservation = cohorts[key][attempt]
            if "result" in reservation or reservation["exploration"] != x:
                raise ValueError("shadow assignment changed after reservation")
            reservation["result"] = row["result"]

    arms = {"control": [], "guided": [], "common": [], "independent": []}
    carry_in = collections.Counter()
    for key, probes in cohorts.items():
        first = probes.pop(key[-1], None)
        if first is None:
            if probes:
                carry_in[next(iter(probes.values()))["exploration"]["arm"]] += 1
            continue
        x = first["exploration"]
        # Missing results retain their full debit. A reconnect can schedule the
        # same still-fresh confirmation on new demand. Only the last reservation
        # may have a result, since any result retires the initial assignment.
        followups = list(probes.values())
        if (any(r["exploration"] != x or r["attempt"] <= first["attempt"] for r in followups)
                or any("result" in r for r in followups[:-1])):
            raise ValueError("inconsistent shadow confirmation")
        if x["arm"] not in arms or (x["arm"] == "guided" and not x.get("git_success_at")):
            raise ValueError("invalid shadow arm")
        contrast = 0 < x["with_git_success"] < x["eligible"]
        if contrast != (x["arm"] in ("guided", "control")):
            raise ValueError("invalid shadow comparison set")
        if x["arm"] == "independent" and (x["with_git_success"] or x.get("git_success_at")
                                          or x.get("block_started_at")):
            raise ValueError("unexpected cross-host evidence")
        if x.get("git_success_at"):
            age = timestamp(x["started_at"]) - timestamp(x["git_success_at"])
            if not 0 <= age < 900:
                raise ValueError("invalid shadow evidence age")
        arms[x["arm"]].append((first, followups))
    return arms, carry_in


def experiment_summary(arms, carry_in, end):
    n = sum(map(len, arms.values()))
    return dict(**block_outcomes(arms, end), assigned=n, carry_in=carry_in,
                randomized_pct=percent(n-len(arms["common"]), n),
                arms={arm: arm_outcomes(pairs, end) for arm, pairs in arms.items()},
                by_pool={pool: {arm: arm_outcomes([pair for pair in pairs
                                                   if pair[0]["exploration"]["in_main"] == main], end)
                                for arm, pairs in arms.items()}
                         for pool, main in (("main", True), ("outside", False))})


def formation_summary(rows, end):
    """Pool first/confirmation cohorts across policies without inventing an A/B arm."""
    arms, carry = assignment_groups(rows)
    pairs = [pair for group in arms.values() for pair in group]
    result = dict(score_formation=dict(
        **arm_outcomes(pairs, end), carry_in=sum(carry.values()),
        by_pool={pool: arm_outcomes([pair for pair in pairs
                                     if pair[0]["exploration"]["in_main"] == main], end)
                 for pool, main in (("main", True), ("outside", False))}))
    arms.pop("independent")
    carry.pop("independent", None)
    if any(arms.values()) or carry:
        result["cross_host"] = experiment_summary(arms, sum(carry.values()), end)
    return result


def scheduling_summary(decisions):
    urgent = [d for d in decisions if d["urgent"]]
    first = [d["demand_left_ms"] for d in decisions if d["action"] == "first"]
    taken = sum(d["action"] == "confirm" for d in urgent)
    return dict(opportunities=len(decisions), actions=collections.Counter(d["action"] for d in decisions),
                with_pending=sum(d["pending"] > 0 for d in decisions),
                with_ready=sum(d["ready"] > 0 for d in decisions),
                urgent=len(urgent), urgent_taken=taken, urgent_taken_pct=percent(taken, len(urgent)),
                minimum_first_demand_left_ms=min(first, default=None))


def summary(rows, start, end, host):
    trials = collections.defaultdict(dict)
    samples, probes, reservations = {}, {}, set()
    events = collections.Counter()
    snapshots, assignments, decisions = [], [], []
    last = None
    spans = []
    for row in rows:
        at = timestamp(row["at"])
        if at < start or at >= end or row.get("host", host) != host:
            continue
        event = row["event"]
        events[event] += 1
        if event == "ranking" and "score_coverage" in row:
            snapshots.append(row["score_coverage"])
        if event == "ranking" and "scheduling" in row:
            decisions.append(row["scheduling"])
        if event in ("reserved", "probe") and "exploration" in row and not row.get("trial"):
            assignments.append(row)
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
    extra = {"prior_coverage_pct": {kind: percent(len(samples) - counts["unknown"], len(samples))
                                    for kind, counts in coverage.items()}}
    if snapshots:
        extra["score_coverage"] = score_coverage(snapshots)
    if assignments:
        extra.update(formation_summary(assignments, end))
    if decisions:
        extra["scheduling"] = scheduling_summary(decisions)
    return dict(**extra, events=events, observed_seconds=sum(lengths), longest_span_seconds=max(lengths, default=0),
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
