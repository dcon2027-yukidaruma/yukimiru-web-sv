"""Regression checks for the isolated synthetic experiment."""

import json
import sys
import tempfile
import unittest
from dataclasses import replace
from pathlib import Path
from unittest.mock import patch

import numpy as np
from compare import (
    Inputs,
    check_version,
    fit,
    forecast_gate,
    infer,
    main,
    ranked,
    select,
)

from snowfall_prediction import model, synthetic, training


class Comparison(unittest.TestCase):
    def test_label_isolation(self):
        train = synthetic.generate_experiments(40)
        mass, score = training._examples(train[:-1])
        lr, ridge = fit(mass, binary=True), fit(score, binary=False)
        net = model.load_model()
        sample = replace(train[-1], threshold_kg=train[-1].readings[-1][4] + 0.5)
        below = replace(sample, observed_masses=(0.0,) * 72)
        above = replace(sample, observed_masses=(10.0,) * 72)
        self.assertIsNone(below.limit_hour)
        self.assertEqual(above.limit_hour, 1)
        a, b = Inputs.from_case(below), Inputs.from_case(above)
        self.assertFalse(hasattr(a, "observed_masses"))
        self.assertFalse(hasattr(a, "limit_hour"))
        self.assertEqual(infer(a, lr, ridge, net), infer(b, lr, ridge, net))

    def test_equality_and_tie_policy(self):
        self.assertTrue(forecast_gate((0.0,)))
        self.assertFalse(forecast_gate((1e-8,)))
        inputs = Inputs.from_case(synthetic.generate_experiments(1)[0])
        end = model.slots_within(inputs.as_of)[0].end_hour
        self.assertFalse(ranked(inputs, end)[0]["before_limit"])
        self.assertTrue(ranked(inputs, end + 1)[0]["before_limit"])
        slots = ranked(inputs, 72)[:2]
        slots[0]["score"] = 0.8
        slots[1]["score"] = 0.81
        self.assertEqual(select(slots, 72, 0.0)["candidate"], slots[1])
        self.assertEqual(select(slots, 72, model.SCORE_TIE)["candidate"], slots[0])

    def test_reject_different_version_or_invalid_training(self):
        with self.assertRaisesRegex(ValueError, "model artifact"):
            check_version(replace(model.load_model(), version="different"))
        with patch.dict("compare.SOURCE", {"model.py": "different"}):
            with self.assertRaisesRegex(ValueError, "model.py"):
                check_version(model.load_model())
        with self.assertRaisesRegex(ValueError, "constant"):
            fit((np.ones((3, 2)), [1, 1, 0]), binary=False)

    def test_cli_results_and_existing_directory(self):
        with tempfile.TemporaryDirectory() as temp:
            target = Path(temp) / "experiment"
            with patch.object(sys, "argv", ["compare", "--output-dir", str(target)]):
                main()
                path = target / "results.json"
                original = path.read_bytes()
                with patch("sys.stderr"), self.assertRaises(SystemExit):
                    main()
                self.assertEqual(original, path.read_bytes())
        report = json.loads(original)
        self.assertEqual(report["training_rows"], [13003, 5747])
        self.assertEqual(report["validation"]["metrics"]["deployed_dl"]["cases"], 350)
        for split, counts in {
            "test": [102, 173, 166, 171, 158, 170],
            "extra": [573, 874, 881, 871, 858, 868],
        }.items():
            metrics = report[split]["metrics"]
            methods = [
                "constant",
                "forecast_rule_tie02",
                "logistic_tie02",
                "dl_gate_tie02",
                "logistic_ridge",
                "deployed_dl",
            ]
            self.assertEqual([metrics[k]["exact_decision_matches"] for k in methods], counts)
        dl = report["test"]["metrics"]["deployed_dl"]
        self.assertEqual(dl["exact_recommendations"], 62)
        self.assertEqual(dl["missed_candidate_cases"], 7)
        self.assertEqual(dl["actual_recommendations"], 84)
        self.assertEqual(dl["proposals_ending_at_or_after_limit"], 1)
        self.assertNotIn("failure_examples", dl)


if __name__ == "__main__":
    unittest.main()
