"""Run python3 scripts/replay_exploration.py ARCHIVE rewards.json.

Use the same JSONL archive as logs replay-rewards --events --json.
Reports observed exposure, never estimates replacement outcomes. Trial thinning
uses source/purpose/network because receipts omit the address family.
"""
import argparse
from collections import Counter, defaultdict, deque
from datetime import datetime
import json
import math
from pathlib import Path
import re


def stamp(value):
    dt = datetime.fromisoformat(re.sub(r"(\.\d{6})\d+", r"\1", value.replace("Z", "+00:00")))
    if not dt.tzinfo:
        raise ValueError("timestamp must include zone")
    return dt.timestamp()


def bandwidth(rows):
    proofs = []
    peers = 0
    waiting = Counter()
    for row in rows:
        if row.get("lookback_only") or not row["in_snapshot"]:
            continue
        if row.get("scoring_model") != "bandwidth_delivery_v1":
            raise ValueError("requires bandwidth_delivery_v1")
        if row["eligibility"] == "needs_comparison":
            pairs = row.get("comparisons") or []
            waiting["total"] += 1
            waiting["no_qualified_proof"] += "no_qualified_bandwidth_evidence" in row["change"]["reasons"]
            waiting["any_comparable"] += any(p.get("comparable") for p in pairs)
            waiting["any_pair"] += bool(pairs)
            # Diagnostic only. Legacy comparisons do not supply bandwidth proof.
            rates = [(p["own_mb_per_second"], p["peer_mb_per_second"])
                     for p in pairs if p.get("comparable")]
            waiting["strict_advantage"] += any(min(a) > max(b) > 0 for a, b in rates)
            waiting["mean_advantage"] += any(sum(a) > sum(b) > 0 for a, b in rates)
            waiting["mean_advantage_above_1MBps"] += any(
                sum(a) > sum(b) > 0 and min(a) > 1 for a, b in rates)
        b = row.get("bandwidth")
        if not b:
            continue
        peers += bool(b.get("peer"))
        age = stamp(row["at"]) - stamp(row["evidence_at"])
        rate = max(1, b["scoring_bytes_per_second"] / 1e6)
        base = .6 * min(1, math.log(rate, 20)) * b["confidence"] * 2 ** (-age / 120)
        clock = (row["runtime_id"], row["configuration_id"], row["revision"])
        proofs.append((clock, b["proof_id"], age, base, b["relative_bonus"], row["points_as_of"] > 0))
    scenarios = []
    for minimum in (.02, .015, .01):
        for lifetime in (120, 180, 300):
            for bonus in (True, False):
                clocks, ids = set(), set()
                changed = 0
                for clock, key, age, base, extra, logged in proofs:
                    positive = 0 <= age < lifetime and base * (1 + bonus * extra) >= minimum
                    changed += positive != logged
                    if positive:
                        clocks.add(clock)
                        ids.add(key)
                scenarios.append(dict(minimum=minimum, lifetime=lifetime, peer_bonus=bonus,
                                      positive_clocks=len(clocks), proofs=len(ids), changed_rows=changed))
    return dict(waiting=waiting, peer_proof_rows=peers, recorded_proof_rows=len(proofs), scenarios=scenarios)


def events(directory, since, until):
    trials, opened, replies = [], defaultdict(list), {}
    receipts = 0
    for path in directory.glob("*.jsonl"):
        with path.open("rb") as stream:
            for line in stream:
                selected = b"[SmartExternalReward]" in line and b"external_reward_selected" in line
                if not selected and b"[SmartObservation]" not in line:
                    continue
                if not selected and b"association_opened" not in line and b"first_reply" not in line:
                    continue
                msg = json.loads(line)["message"]
                event = json.loads(msg[msg.index("{"):])
                at = stamp(event["at"])
                if not since <= at < until:
                    continue
                identity = event["runtime_id"], event["configuration_id"]
                if selected:
                    receipts += 1
                    c = event["selection_comparison"]
                    if c.get("trial"):
                        trials.append((at - c.get("selection_elapsed_ms", 0) / 1000, at, event))
                elif event["event"] == "association_opened":
                    opened[identity, event["source_ip"], event["node"], event["group"]].append((at, event))
                elif event["event"] == "first_reply" and event.get("downloaded_bytes", 0) > 0:
                    replies[identity, event["flow_id"]] = at
    trials.sort(key=lambda t: t[:2])
    # No shared receipt/flow key. Reject ambiguous joins in either direction.
    links = defaultdict(list)
    for start, at, event in trials:
        if event["network"] != "udp":
            continue
        identity = event["runtime_id"], event["configuration_id"]
        key = (identity, event["source_ip"], *event["chains"][:2])
        host = event["destination"]
        matches = [(ts, f) for ts, f in opened[key] if 0 <= ts - at < .01 and
                   (host in (f["destination"], f.get("target")) or
                    (f["destination"].startswith("*.") and host.endswith(f["destination"][1:])))]
        if len(matches) == 1:
            ts, flow = matches[0]
            links[identity, flow["flow_id"]].append((ts, event))
    for key, hits in links.items():
        if len(hits) == 1 and replies.get(key, 0) >= hits[0][0]:
            hits[0][1]["reply_at"] = replies[key]
    return receipts, trials


def exposure(trials, window, threshold, clear):
    # Evaluate before the dial. Only completed feedback is available.
    feedback = []
    for order, (start, at, event) in enumerate(trials):
        c = event["selection_comparison"]
        if event["network"] != "udp":
            continue
        runtime = event["runtime_id"]
        if c.get("fallback_reason") == "preferred_attempt_timeout":
            feedback.append((at, order, (runtime, c["udp_preferred_id"]), True))
        if clear and "reply_at" in event:
            feedback.append((event["reply_at"], order, (runtime, c["udp_winner_id"]), False))
    pending = deque(sorted(feedback))
    history, latest = defaultdict(lambda: deque(maxlen=threshold)), {}
    marked, automatic = Counter(), Counter()
    for start, _, event in trials:
        if event["network"] != "udp":
            continue
        while pending and pending[0][0] < start:
            at, order, key, timeout = pending.popleft()
            if order <= latest.get(key, -1):
                continue
            latest[key] = order
            if timeout:
                history[key].append(at)
            else:
                history[key].clear()
        c = event["selection_comparison"]
        prior = history[event["runtime_id"], c["udp_preferred_id"]]
        if len(prior) == threshold and prior[0] > start - window:
            reason = c.get("fallback_reason") or "preferred_won"
            marked[reason] += 1
            if event.get("chains", [None, None])[1] == "⚡ 自动选择":
                automatic[reason] += 1
            if reason == "preferred_attempt_timeout":
                marked["observed_timeout_ms"] += c["preferred_attempt_ms"]
    return dict(seconds=window, threshold=threshold, clear_on_matched_reply=clear, marked=marked, automatic=automatic)


def cadence(trials, mode):
    counts, recent = Counter(), defaultdict(deque)
    retained, ids = Counter(), set()
    for start, at, event in trials:
        network = event["network"]
        key = (event["runtime_id"], event["source_ip"], event["request_purpose"], network)
        history = recent[key]
        while history and history[0] <= start - 300:
            history.popleft()
        # Count only retained, completed trials in the rolling evidence window.
        dense = sum(t < start for t in history) >= 4
        counts[key] += 1
        if counts[key] % 2 == 0 and (mode == "half" or mode == "adaptive" and dense):
            continue
        if history and at < history[-1]:
            history.insert(sum(t <= at for t in history), at)
        else:
            history.append(at)
        retained[network] += 1
        c = event["selection_comparison"]
        if c.get("fallback_reason"):
            retained[network + "_fallback"] += 1
        if network == "udp":
            ids.add((event["runtime_id"], c["udp_preferred_id"]))
    return dict(mode=mode, retained=retained, distinct_udp_preferences=len(ids))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path)
    parser.add_argument("rewards", type=Path)
    args = parser.parse_args()
    report = json.loads(args.rewards.read_bytes())
    if report["archive_gap_records"] or report["incomplete_audit_snapshots"] or report["incomplete_decisions"]:
        parser.error("requires a complete replay window")
    count, trials = events(args.archive, stamp(report["since"]), stamp(report["until"]))
    if count != report["selected_receipts"] or len(report["rows"]) != report["complete_decisions"]:
        parser.error("archive or decision count mismatch")
    result = dict(since=report["since"], until=report["until"], trials=len(trials),
                  matched_replies=sum("reply_at" in e for _, _, e in trials),
                  udp=[exposure(trials, w, n, clear) for w in (1800, 7200)
                       for n in (2, 3) for clear in (False, True)],
                  bandwidth=bandwidth(report["rows"]),
                  cadence=[cadence(trials, mode) for mode in ("all", "half", "adaptive")],
                  limits="Observed trials only. Process-local UDP IDs, inferred replies, no address family or alternate outcomes.")
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
