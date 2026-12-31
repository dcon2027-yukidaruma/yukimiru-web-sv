"""Offline comparison of 72-hour synthetic recommendations. No service calls."""

import argparse
import json
from dataclasses import dataclass
from datetime import datetime
from hashlib import sha256
from importlib.resources import files
from pathlib import Path

import numpy as np

from snowfall_prediction import model, synthetic, training

# This experiment relies on the feature order and scoring policy of this revision.
SOURCE = {
    "model.py": "166049b3f4cfb8dbfde5664cc2010e88837ffa5f940ec99339f00e60a650e502",
    "synthetic.py": "60e1c3894a2fb7d322e50f21acf0ee564decaa9cefe8f7eb9f218c9200d8c3f7",
    "training.py": "ffe443abc4fcc987a2665de3fea7224d19acbf642b2b01729f40e5d80c796729",
}
VERSION = "snow-removal-v1-f4bfc79dbcfc"
SEED, EXTRA_SEED = 61362, 61363


def check_version(net):
    if net.version != VERSION:
        raise ValueError("check the model artifact before comparing this revision")
    for name, expected in SOURCE.items():
        data = files("snowfall_prediction").joinpath(name).read_bytes()
        if sha256(data.replace(b"\r\n", b"\n")).hexdigest() != expected:
            raise ValueError(f"review the feature and evaluation contract in {name}")


@dataclass(frozen=True)
class Inputs:
    """The inference boundary intentionally excludes future masses and case IDs."""

    as_of: datetime
    readings: tuple[model.Reading, ...]
    forecast: tuple[model.WeatherHour, ...]
    threshold_kg: float

    @classmethod
    def from_case(cls, case):
        return cls(case.as_of, case.readings, case.forecast, case.threshold_kg)


@dataclass(frozen=True)
class Linear:
    mean: np.ndarray
    std: np.ndarray
    weights: np.ndarray

    def __call__(self, features):
        z = (np.asarray(features) - self.mean) / self.std
        return float(self.weights[0] + self.weights[1:] @ z)


def fit(examples, *, binary):
    """Train either penalized logistic regression or ridge on training endpoints."""
    features, targets = map(np.asarray, examples)
    mean, std = features.mean(0), features.std(0)
    if not np.all(std > 0):
        raise ValueError("constant or invalid training feature")
    x = np.column_stack((np.ones(len(features)), (features - mean) / std))
    penalty = np.eye(x.shape[1])
    penalty[0, 0] = 0  # Do not penalize the intercept.
    if not binary:
        return Linear(mean, std, np.linalg.solve(x.T @ x + penalty, x.T @ targets))
    w = np.zeros(x.shape[1])
    for _ in range(100):
        p = 1 / (1 + np.exp(-np.clip(x @ w, -60, 60)))
        gradient = x.T @ (p - targets) + penalty @ w
        hessian = (x.T * (p * (1 - p))) @ x + penalty
        step = np.linalg.solve(hessian, gradient)
        w -= step
        if np.max(np.abs(step)) < 1e-9:
            return Linear(mean, std, w)
    raise ArithmeticError("logistic regression did not converge")


def forecast_gate(features):
    # (threshold - current mass - maximum forecast net gain) / 0.5
    return features[0] <= 0.0


def cutoffs(inputs, logistic, net):
    gates = {
        "forecast_rule": forecast_gate,
        "logistic": lambda x: logistic(x) >= 0.0,
        "dl_gate": lambda x: model._probability(model._network(net.mass_layers, x)) >= 0.5,
    }
    if inputs.readings[-1][4] >= inputs.threshold_kg:
        return {name: 0 for name in gates}
    ends = {slot.end_hour for slot in model.slots_within(inputs.as_of)} | {model.HORIZON}
    rows = {
        h: model.mass_features(inputs.readings, inputs.forecast[:h], inputs.threshold_kg)[
            : model.MASS_FEATURES
        ]
        for h in sorted(ends)
    }
    # Like predict(), later slots remain blocked after the first positive endpoint.
    return {
        name: next((h for h, x in rows.items() if gate(x)), None)
        for name, gate in gates.items()
    }


def select(slots, cutoff, tie):
    return model.select_outlook(
        slots, already_reached=cutoff == 0, reaches_limit=cutoff is not None, score_tie=tie
    )


def ranked(inputs, cutoff, ridge=None):
    slots = []
    for slot in model.slots_within(inputs.as_of):
        hours = inputs.forecast[slot.end_hour - model.SLOT_DURATION : slot.end_hour]
        eligible = cutoff is None or slot.end_hour < cutoff
        if ridge is None:
            # Known weather rule also defines the synthetic target for feasible slots.
            value = model.weather_target(*model.weather_conditions(hours)) if eligible else 0
        else:
            context = model.mass_features(
                inputs.readings, inputs.forecast[: slot.end_hour], inputs.threshold_kg
            )
            value = min(1.0, max(0.0, ridge(context + model.weather_features(hours))))
        slots.append(model.slot_result(slot, hours, value, eligible))
    return slots


def infer(inputs, logistic, ridge, net):
    when = cutoffs(inputs, logistic, net)
    fixed = 0 if inputs.readings[-1][4] >= inputs.threshold_kg else None
    items = {"constant": select(ranked(inputs, fixed), fixed, 0.0)}
    for name, h in when.items():
        slots = ranked(inputs, h)
        items[name] = select(slots, h, 0.0)
        items[name + "_tie02"] = select(slots, h, model.SCORE_TIE)
    h = when["logistic"]
    items["logistic_ridge"] = select(ranked(inputs, h, ridge), h, model.SCORE_TIE)
    dl = model.predict(
        net,
        as_of=inputs.as_of,
        threshold_kg=inputs.threshold_kg,
        readings=inputs.readings,
        hours=inputs.forecast,
    )
    items["deployed_dl"] = dl
    items["deployed_tie00"] = select(dl["slots"], when["dl_gate"], 0.0)
    gate = items["dl_gate"]
    if gate["status"] != dl["status"] or [r["before_limit"] for r in gate["slots"]] != [
        r["before_limit"] for r in dl["slots"]
    ]:
        raise ValueError("DL gate and distributed model disagree on eligibility")
    return items


def paired(a, b):
    # Resample independent experiments, not the correlated endpoints within each case.
    delta = a.astype(int) - b.astype(int)
    rng = np.random.default_rng(4216)
    counts = np.bincount(delta + 1, minlength=3)
    draws = rng.multinomial(len(delta), counts / len(delta), size=20000)
    diff = (draws[:, 2] - draws[:, 0]) * 100 / len(delta)
    return {
        "alt_only": int((a & ~b).sum()),
        "deployed_only": int((~a & b).sum()),
        "difference_points": round(float(100 * delta.mean()), 3),
        "paired_bootstrap_95_points": np.quantile(diff, [0.025, 0.975]).round(3).tolist(),
    }


def evaluate(cases, logistic, ridge, net):
    preds = {e.id: infer(Inputs.from_case(e), logistic, ridge, net) for e in cases}
    if len(preds) != len(cases):
        raise ValueError("duplicate experiment ID")
    truth = [
        training._decision_key(synthetic.reference_outlook(e, e.limit_hour)) for e in cases
    ]
    summary, correct = {}, {}
    for name in preds[cases[0].id]:
        result = training.evaluate(cases, lambda e, key=name: preds[e.id][key])
        result.pop("failure_examples")
        result.pop("late_proposal_examples")
        both = result["status_confusion_reference_then_model"].get("candidate:candidate", 0)
        result["missed_candidate_cases"] = result["expected_recommendations"] - both
        result["unneeded_candidates"] = result["actual_recommendations"] - both
        summary[name] = result
        correct[name] = np.array(
            [
                training._decision_key(preds[e.id][name]) == expected
                for e, expected in zip(cases, truth, strict=True)
            ]
        )
        if int(correct[name].sum()) != result["exact_decision_matches"]:
            raise ValueError("mismatched evaluation counts")
    pairs = {
        name + "_minus_deployed": paired(hits, correct["deployed_dl"])
        for name, hits in correct.items()
        if name != "deployed_dl"
    }
    return {"metrics": summary, "pairs": pairs}


def compare():
    net = model.load_model()
    check_version(net)
    data = synthetic.generate_experiments(1550, seed=SEED)
    mass, score = training._examples(data[:1000])
    logistic = fit(mass, binary=True)
    ridge = fit(score, binary=False)
    report = {
        "data": "synthetic only",
        "model": net.version,
        "numpy": np.__version__,
        "seed": SEED,
        "split": [1000, 350, 200],
        "extra_seed": EXTRA_SEED,
        "extra_n": 1000,
        "training_rows": [len(mass[0]), len(score[0])],
    }
    for name, cases in (
        ("validation", data[1000:1350]),
        ("test", data[1350:]),
        ("extra", synthetic.generate_experiments(1000, seed=EXTRA_SEED)),
    ):
        report[name] = evaluate(cases, logistic, ridge, net)
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output-dir", type=Path, required=True, help="new directory")
    args = parser.parse_args()
    if args.output_dir.exists():
        parser.error("output directory already exists")
    content = json.dumps(compare(), indent=2, allow_nan=False) + "\n"
    args.output_dir.mkdir()
    with (args.output_dir / "results.json").open("x", encoding="utf-8") as out:
        out.write(content)


if __name__ == "__main__":
    main()
