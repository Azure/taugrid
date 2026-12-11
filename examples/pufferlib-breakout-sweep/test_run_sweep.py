#!/usr/bin/env python3
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

import json
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import run_sweep


SAMPLE_LOG = """
Compiling ocean/breakout/breakout.cu -> puffer...
sweep run=0 score=120.5 cost=1.50 steps=55000000 random=1 gp_obs=0 pareto=1
sweep worker run=1 failed; marking sample bad
sweep run=2 score=862.5129 cost=3.16 steps=66846720 random=0 gp_obs=32 pareto=4
sweep run=3 score=nan cost=2.00 steps=10000000 random=0 gp_obs=33 pareto=4
sweep run=4 score=810.0 cost=1.20 steps=54000000 random=0 gp_obs=34 pareto=5
"""


class RunSweepMetricsTest(unittest.TestCase):
    def test_parse_sweep_log_emits_valid_taugrid_jsonl(self):
        rows = run_sweep.parse_sweep_log(SAMPLE_LOG, base_timestamp=1700000000.0)
        self.assertEqual([r["_step"] for r in rows], [0, 2, 4])
        self.assertEqual([r["best_score"] for r in rows], [120.5, 862.5129, 862.5129])
        self.assertEqual([r["is_random"] for r in rows], [1, 0, 0])
        self.assertEqual([r["pareto_size"] for r in rows], [1, 4, 5])
        self.assertEqual(rows[1]["gp_obs"], 32)
        self.assertAlmostEqual(rows[0]["sps"], 55000000 / 1.5, places=2)
        self.assertLess(rows[0]["_timestamp"], rows[1]["_timestamp"])
        self.assertLess(rows[1]["_timestamp"], rows[2]["_timestamp"])
        for row in rows:
            encoded = json.dumps(row, sort_keys=True, allow_nan=False)
            self.assertIn('"_step"', encoded)
            self.assertIn('"_timestamp"', encoded)


if __name__ == "__main__":
    unittest.main()
