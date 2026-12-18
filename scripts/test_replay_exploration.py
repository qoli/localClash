import unittest

from replay_exploration import bandwidth, cadence, exposure


def trial(start, end, timeout=True, runtime="one", reply=None):
    c = {"udp_preferred_id": "a", "udp_winner_id": "b" if timeout else "a"}
    if timeout:
        c.update(fallback_reason="preferred_attempt_timeout", preferred_attempt_ms=5)
    event = dict(selection_comparison=c, runtime_id=runtime, network="udp",
                 source_ip="sample", request_purpose="general")
    if reply is not None:
        event["reply_at"] = reply
    return start, end, event


class ReplayTest(unittest.TestCase):
    def test_feedback_order_and_runtime(self):
        rows = [trial(0, 1), trial(2, 5), trial(3, 6, False, reply=9.5),
                trial(7, 8, False, runtime="two"), trial(8, 9), trial(10, 11)]
        # The reply at 9.5 is older in trial order than the timeout at 9.
        marked = exposure(rows, 7200, 2, True)["marked"]
        self.assertEqual(marked, {"preferred_attempt_timeout": 2, "observed_timeout_ms": 10})
        rows[4] = trial(8, 9, False)
        self.assertEqual(exposure(rows, 7200, 2, True)["marked"], {"preferred_won": 1})

    def test_expiry_and_first_reply(self):
        rows = [trial(0, 1), trial(2, 3), trial(7201, 7202)]
        self.assertFalse(exposure(rows, 7200, 2, True)["marked"])
        rows.insert(2, trial(4, 5, False, reply=7))
        rows.insert(3, trial(6, 7, False))
        rows.insert(4, trial(8, 9, False))
        self.assertEqual(exposure(rows, 7200, 2, True)["marked"], {"preferred_won": 2})

    def test_cadence(self):
        rows = [trial(i, i + .1) for i in range(8)]
        rows.extend([trial(400, 401), trial(402, 403)])
        self.assertEqual([cadence(rows, mode)["retained"]["udp"]
                          for mode in ("all", "half", "adaptive")], [10, 5, 8])

    def test_clock_and_proof_deduplication(self):
        row = dict(in_snapshot=True, eligibility="eligible", runtime_id="r",
                   configuration_id="c", revision=1, scoring_model="bandwidth_delivery_v1",
                   at="2026-12-18T08:02:00+08:00", evidence_at="2026-12-18T00:00:00Z",
                   points_as_of=.03, bandwidth=dict(proof_id="p", confidence=.1,
                                                  scoring_bytes_per_second=20e6, relative_bonus=0))
        scenarios = bandwidth([row, row])["scenarios"]
        self.assertEqual(scenarios[0]["positive_clocks"], 0)
        self.assertEqual(scenarios[4]["positive_clocks"], 1)
        self.assertEqual(scenarios[4]["proofs"], 1)
        self.assertEqual(scenarios[4]["changed_rows"], 0)
