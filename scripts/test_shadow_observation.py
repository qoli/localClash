import datetime
import runpy
import unittest
from pathlib import Path


summary = runpy.run_path(str(Path(__file__).with_name("shadow-observation.py")))["summary"]
RAW = "raw.githubusercontent.com"


def at(seconds):
    return datetime.datetime.fromtimestamp(seconds, datetime.timezone.utc).isoformat()


def exposure(arm, start, attempt, duration=None, main=True, ok=True):
    x = dict(arm=arm, first_attempt=attempt, started_at=at(start), in_main=main,
             eligible=3, with_git_success=int(arm != "common"))
    if arm == "guided":
        x["git_success_at"] = at(start-1)
    out = []
    for i, t in enumerate([start] if duration is None else [start, start+duration]):
        r = dict(at=at(t), event="reserved", host=RAW, profile="raw-v1", attempt=attempt+i,
                 endpoint_id=str(attempt), exploration=x)
        out.append(r)
        out.append(dict(r, event="probe", at=at(t+1), result=dict(at=at(t+1), tls_bytes=900,
                        outcome="ok" if ok else "tls")))
    return out


def report(rows, end=5000, start=0):
    return summary(sorted(rows, key=lambda r: r["at"]), start, end, RAW)


class ShadowObservationTest(unittest.TestCase):
    def test_matched_blocks_require_two_mature_arms(self):
        rows = (exposure("guided", 20, 1, 200) + exposure("control", 300, 3, ok=False)
                + exposure("common", 400, 4, 215, main=False)
                + exposure("guided", 800, 6, main=False))
        for row in rows:
            x = row["exploration"]
            if x["arm"] != "common":
                x["block_started_at"] = at(20 if x["in_main"] else 800)
        early = report(rows, end=1100)["cross_host"]["blocks"]
        self.assertEqual((early["pending"], early["incomplete"], early["mature"]), (1, 1, 0))
        self.assertIsNone(early["matched"]["guided"]["confirmed_pct"])
        self.assertEqual(early["mature_confirmations"], {})
        self.assertIsNone(early["matched"]["guided"]["confirmed_per_100_slots"])
        data = report(rows)["cross_host"]["blocks"]
        self.assertEqual((data["pending"], data["incomplete"], data["mature"]), (0, 1, 1))
        self.assertEqual(data["matched"]["guided"]["confirmed_pct"], 100)
        self.assertEqual(data["matched"]["control"]["confirmed_pct"], 0)
        self.assertEqual(data["mature_first_arm"], {"guided": 1})
        self.assertEqual(data["mature_confirmations"], {"guided_only": 1})
        rows[4]["exploration"].update(arm="guided", git_success_at=at(299))
        with self.assertRaises(ValueError):
            report(rows)

    def test_confirmation_gaps_and_request_costs(self):
        first = exposure("guided", 10, 1)[:1]
        failed = exposure("guided", 100, 2, ok=False)
        no_slot = exposure("guided", 200, 3)
        interrupted = exposure("guided", 300, 4, 215)[:-1]
        failed_again = exposure("guided", 600, 6, 215)
        failed_again[-1]["result"]["outcome"] = "timeout"
        expired = exposure("guided", 900, 8, 900)
        success = exposure("guided", 2000, 10, 225)
        pending = exposure("guided", 4300, 12, 200)
        rows = first + failed + no_slot + interrupted + failed_again + expired + success + pending
        a = report(rows)["cross_host"]["arms"]["guided"]
        self.assertEqual((a["pending"], a["mature"], a["confirmed"]), (1, 7, 1))
        self.assertEqual(a["mature_outcomes"], dict(first_missing=1, first_failed=1, no_followup=1,
                         followup_missing=1, followup_failed=1, invalid_interval=1, confirmed=1))
        self.assertEqual(a["mature_reserved_slots"], 11)
        self.assertEqual(a["confirmed_per_100_slots"], 9.0909)
        self.assertEqual(a["mature_accounted_bytes"], 9*900 + 2*65536)

    def test_complete_block_agreement_and_order(self):
        rows = []
        for i, (a, b) in enumerate([(200, 200), (200, None), (None, None), (None, 200)]):
            start = 10 + i*650
            block = (exposure("control", start, 4*i+1, a)
                     + exposure("guided", start+300, 4*i+3, b))
            for row in block:
                row["exploration"]["block_started_at"] = at(start)
            rows.extend(block)
        out = report(rows)["cross_host"]["blocks"]
        self.assertEqual(out["mature_first_arm"], {"control": 4})
        self.assertEqual(out["mature_confirmations"],
                         dict(both=1, control_only=1, guided_only=1, neither=1))
        for arm in ("control", "guided"):
            self.assertEqual(out["matched"][arm]["confirmed_per_100_slots"], 33.3333)

    def test_interrupted_confirmation_can_resume_without_double_credit(self):
        rows = exposure("guided", 20, 1, 230)[:-1]
        rows.append(dict(rows[-1], event="interrupted", at=at(260)))
        retry = dict(rows[2], attempt=3, at=at(310))
        result = dict(retry, event="probe", at=at(311),
                      result=dict(at=at(311), outcome="ok", tls_bytes=950))
        rows += [retry, result] + exposure("control", 400, 4, 230)
        for row in rows:
            row["exploration"]["block_started_at"] = at(20)
        data = report(rows)
        self.assertEqual(data["uncompleted_reservations"], 1)
        block = data["cross_host"]["blocks"]
        self.assertEqual(block["mature_confirmations"], {"both": 1})
        a = block["matched"]["guided"]
        self.assertEqual((a["assigned"], a["confirmed"], a["mature_reserved_slots"]), (1, 1, 3))
        self.assertEqual(a["mature_reserved_without_result"], 1)
        self.assertEqual(a["mature_accounted_bytes"], 65536+900+950)
        # A further reservation after a completed confirmation is maintenance,
        # and must never carry the original allocation.
        with self.assertRaises(ValueError):
            report(rows + [dict(retry, attempt=6, at=at(800))])

    def test_randomization_and_coverage(self):
        rows = (exposure("guided", 20, 1, 200) + exposure("control", 300, 3, ok=False)
                + exposure("common", 400, 4, 215, main=False))
        rows += [dict(r, host="github.com") for r in rows]
        rows += [dict(r, trial={"held": True}, event="reserved") for r in rows[:1]]
        for active, eligible, scored in [(True, 20, 3), (True, 10, 1), (False, 200, 20)]:
            rows.append(dict(host=RAW, event="ranking", at=at(1200),
                             score_coverage=dict(active=active, eligible=eligible, scored=scored,
                                                 main_eligible=5, main_scored=1, scored_by_arm={"guided": 1})))
        data = report(rows)
        self.assertEqual(data["score_coverage"]["scored_pct"], 13.3333)
        self.assertEqual(data["score_coverage"]["main_pct"], 20)
        self.assertEqual(data["score_coverage"]["outside_pct"], 10)
        self.assertEqual(data["score_coverage"]["scored_slots_by_arm"], {"guided": 2})
        x = data["cross_host"]
        self.assertEqual(x["randomized_pct"], 66.6667)
        self.assertEqual(x["arms"]["guided"]["confirmed_pct"], 100)
        self.assertEqual(x["arms"]["guided"]["mature_tls_bytes"], 1800)
        self.assertEqual(x["arms"]["control"]["first_success_pct"], 0)
        self.assertEqual(x["by_pool"]["outside"]["common"]["confirmed"], 1)
        self.assertIsNone(x["by_pool"]["outside"]["guided"]["confirmed_pct"])

    def test_cutoff_partial_and_carry_in(self):
        rows = exposure("guided", 100, 1, 220)
        data = report(rows)["cross_host"]["arms"]["guided"]
        self.assertEqual(data["confirmed"], 1)
        self.assertNotIn("result", rows[0])
        x = report(rows, end=600)["cross_host"]["arms"]["guided"]
        self.assertEqual(x["pending"], 1)
        self.assertIsNone(x["confirmed_pct"])
        x = report(rows, start=250)["cross_host"]
        self.assertEqual(x["carry_in"], 1)
        self.assertEqual(x["assigned"], 0)
        x = report(rows[:-1])["cross_host"]["arms"]["guided"]
        self.assertEqual(x["confirmed"], 0)
        self.assertEqual(x["mature_reserved_without_result"], 1)
        self.assertEqual(x["mature_accounted_bytes"], 65536+900)
        self.assertEqual(report(rows[:1])["cross_host"]["arms"]["guided"]["first_completed"], 0)

    def test_boundaries_and_no_evidence_leak(self):
        for gap, count in ((199, 0), (200, 1), (899, 1), (900, 0)):
            x = report(exposure("control", 1010, 1, gap))["cross_host"]
            self.assertEqual(x["arms"]["control"]["confirmed"], count)
        for instant in (10, 911):
            rows = exposure("guided", 910, 1)
            rows[0]["exploration"]["git_success_at"] = at(instant)
            with self.assertRaises(ValueError):
                report(rows)
        rows = exposure("control", 910, 1, 210)
        rows[-1]["exploration"] = dict(rows[-1]["exploration"], arm="guided")
        with self.assertRaises(ValueError):
            report(rows)
        self.assertNotIn("cross_host", report([]))

    def test_independent_score_formation_and_mixed_history(self):
        rows = (exposure("independent", 10, 1, 201) +
                exposure("independent", 300, 3, main=False) +
                exposure("independent", 400, 4, ok=False) +
                exposure("independent", 4600, 5))
        for r in rows:
            r["exploration"].update(eligible=0, with_git_success=0)
        data = report(rows)
        self.assertNotIn("cross_host", data)
        s = data["score_formation"]
        self.assertEqual((s["mature"], s["pending"], s["confirmed"]), (3, 1, 1))
        self.assertEqual((s["mature_first_successes"], s["followed"]), (2, 1))
        self.assertEqual(s["confirmed_pct"], 33.3333)
        self.assertEqual(s["followup_after_success_pct"], 50)
        self.assertEqual(s["confirmed_after_success_pct"], 50)
        self.assertEqual(s["by_pool"]["outside"]["mature_outcomes"], {"no_followup": 1})
        mixed = report(rows + exposure("common", 1000, 6, 220))
        self.assertEqual(mixed["score_formation"]["confirmed"], 2)
        self.assertEqual(mixed["cross_host"]["assigned"], 1)
        carry = report(rows, start=100)["score_formation"]
        self.assertEqual((carry["carry_in"], carry["confirmed"]), (1, 0))
        rows[0]["exploration"]["git_success_at"] = at(5)
        with self.assertRaises(ValueError):
            report(rows)

    def test_decisions_and_real_demand_use_separate_denominators(self):
        rows = [dict(at=at(i), event="ranking", host=RAW,
                     scheduling=dict(action=a, pending=int(i > 0), ready=int(i > 1),
                                     urgent=i > 1, demand_left_ms=300000-i*60000))
                for i, a in enumerate(["first", "wait_budget", "wait_turn", "confirm", "wait_window"])]
        for i in range(3):
            prior = {"across": dict(endpoint_id="out", in_main=False)} if i == 2 else {}
            rows.append(dict(at=at(i+10), event="comparison", host=RAW,
                             comparison=dict(sample_id=str(i), prior_recommendations=prior,
                                             actual_endpoint_id="in")))
        data = report(rows)
        self.assertEqual(data["prior_coverage_pct"], {"across": 33.3333, "main": 0})
        self.assertEqual(report([])["prior_coverage_pct"], {"across": None, "main": None})
        self.assertEqual(data["scheduling"]["minimum_first_demand_left_ms"], 300000)
        self.assertEqual(data["scheduling"]["urgent_taken_pct"], 33.3333)
        self.assertEqual(data["scheduling"]["opportunities"], 5)
        self.assertNotIn("score_formation", data)


if __name__ == "__main__":
    unittest.main()
