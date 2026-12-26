"""Fit two dense exam models from synthetic experiments and evaluate a later holdout."""

from __future__ import annotations

import argparse
import json
from collections import Counter
from math import sqrt
from pathlib import Path

import numpy as np

from .model import (
    HORIZON,
    LAYERS,
    MASS_FEATURES,
    SLOT_DURATION,
    first_hour_at_limit,
    load_model,
    mass_features,
    predict,
    slots_within,
    weather_conditions,
    weather_features,
    weather_target,
)
from .synthetic import (
    SYNTHETIC_SEED,
    TEST_EXPERIMENTS,
    TRAIN_EXPERIMENTS,
    Experiment,
    generate_experiments,
    reference_outlook,
)

VALIDATION_EXPERIMENTS = 350
EPOCHS = 56
BATCH_SIZE = 128
LEARNING_RATE = 0.003


def _examples(experiments: tuple[Experiment, ...]) -> tuple[tuple, tuple]:
    mass_features_rows = []
    mass_labels = []
    score_features_rows = []
    score_labels = []
    for experiment in experiments:
        limit_hour = experiment.limit_hour
        hours = experiment.forecast
        endpoints = {6, 12, 18, 24, 36, 48, 60, HORIZON}
        for slot in slots_within(experiment.as_of):
            endpoints.add(slot.end_hour)
            interval = hours[slot.end_hour - SLOT_DURATION : slot.end_hour]
            context = mass_features(
                experiment.readings, hours[: slot.end_hour], experiment.threshold_kg
            )
            before_limit = limit_hour is None or slot.end_hour < limit_hour
            score_features_rows.append(context + weather_features(interval))
            score_labels.append(
                weather_target(*weather_conditions(interval)) if before_limit else 0
            )
        for endpoint in sorted(endpoints):
            mass_features_rows.append(
                mass_features(experiment.readings, hours[:endpoint], experiment.threshold_kg)[
                    :MASS_FEATURES
                ]
            )
            mass_labels.append(float(limit_hour is not None and limit_hour <= endpoint))
    return (mass_features_rows, mass_labels), (score_features_rows, score_labels)


def _fit(
    examples: tuple,
    *,
    binary: bool,
    seed: int,
    epochs: int,
) -> list[dict]:
    features, targets = examples
    x = np.asarray(features, dtype=np.float64)
    y = np.asarray(targets, dtype=np.float64).reshape(-1, 1)
    random = np.random.default_rng(seed)
    widths = (x.shape[1], *LAYERS)
    weights = [
        random.normal(scale=sqrt(2 / left), size=(left, right))
        for left, right in zip(widths[:-1], widths[1:], strict=True)
    ]
    biases = [np.zeros(right) for right in widths[1:]]
    parameters = [*weights, *biases]
    first_moments = [np.zeros_like(parameter) for parameter in parameters]
    second_moments = [np.zeros_like(parameter) for parameter in parameters]
    step = 0
    for _ in range(epochs):
        order = random.permutation(len(x))
        for start in range(0, len(order), BATCH_SIZE):
            batch = order[start : start + BATCH_SIZE]
            activations = [x[batch]]
            for weight, bias in zip(weights[:-1], biases[:-1], strict=True):
                activations.append(np.maximum(0, activations[-1] @ weight + bias))
            output = activations[-1] @ weights[-1] + biases[-1]
            if binary:
                output = 1 / (1 + np.exp(-np.clip(output, -60, 60)))
            derivative = (output - y[batch]) / len(batch)
            weight_gradients = []
            bias_gradients = []
            for layer in range(len(weights) - 1, -1, -1):
                weight_gradients.append(activations[layer].T @ derivative)
                bias_gradients.append(derivative.sum(axis=0))
                derivative = (derivative @ weights[layer].T) * (activations[layer] > 0)

            gradients = [*reversed(weight_gradients), *reversed(bias_gradients)]
            step += 1
            for parameter, first, second, gradient in zip(
                parameters, first_moments, second_moments, gradients, strict=True
            ):
                first *= 0.9
                first += 0.1 * gradient
                second *= 0.999
                second += 0.001 * np.square(gradient)
                adjusted_first = first / (1 - 0.9**step)
                adjusted_second = second / (1 - 0.999**step)
                parameter -= (
                    LEARNING_RATE * adjusted_first / (np.sqrt(adjusted_second) + 1e-8)
                )
    return [
        {"weight": weight.T.round(9).tolist(), "bias": bias.round(9).tolist()}
        for weight, bias in zip(weights, biases, strict=True)
    ]


def _wilson_interval(matches: int, total: int) -> list[float] | None:
    if not total:
        return None
    p = matches / total
    z = 1.96
    center = (p + z**2 / (2 * total)) / (1 + z**2 / total)
    radius = z * sqrt((p * (1 - p) + z**2 / (4 * total)) / total) / (1 + z**2 / total)
    return [round(center - radius, 4), round(center + radius, 4)]


def _decision_key(result: dict) -> tuple[str, str | None]:
    return result["status"], result["candidate"]["start"] if result["candidate"] else None


def evaluate(experiments: tuple[Experiment, ...], inference) -> dict:
    decisions = Counter()
    expected_statuses = Counter()
    examples = []
    late_examples = []
    correct = 0
    correct_recommendations = 0
    proposed = 0
    late = 0
    for experiment in experiments:
        limit_hour = experiment.limit_hour
        expected = reference_outlook(experiment, limit_hour)
        actual = inference(experiment)
        expected_statuses[expected["status"]] += 1
        decisions[f"{expected['status']}:{actual['status']}"] += 1
        matches = _decision_key(expected) == _decision_key(actual)
        correct += matches
        correct_recommendations += matches and expected["status"] == "candidate"
        candidate = actual["candidate"]
        proposed += candidate is not None
        too_late = (
            candidate is not None
            and limit_hour is not None
            and candidate["end_hour"] >= limit_hour
        )
        late += too_late
        if not matches or too_late:
            example = {
                "experiment": experiment.id,
                "as_of": experiment.as_of.isoformat(),
                "threshold_kg": round(experiment.threshold_kg, 5),
                "latest_mass_kg": experiment.readings[-1][4],
                "first_hour_at_limit": limit_hour,
                "expected": _decision_key(expected),
                "actual": _decision_key(actual),
                "proposed_end_at_or_after_limit": too_late,
            }
            if too_late:
                late_examples.append(example)
            elif len(examples) < 8:
                examples.append(example)
    return {
        "cases": len(experiments),
        "exact_decision_matches": correct,
        "exact_decision_match_rate_wilson_95": _wilson_interval(correct, len(experiments)),
        "exact_recommendations": correct_recommendations,
        "expected_recommendations": expected_statuses["candidate"],
        "actual_recommendations": proposed,
        "proposals_ending_at_or_after_limit": late,
        "late_proposal_rate_wilson_95": _wilson_interval(late, proposed),
        "reference_status_counts": dict(expected_statuses),
        "status_confusion_reference_then_model": dict(decisions),
        "failure_examples": examples,
        "late_proposal_examples": late_examples,
    }


def _baseline(experiment: Experiment) -> dict:
    limit_hour = first_hour_at_limit(
        current_mass=experiment.readings[-1][4],
        future_masses=(),
        threshold_kg=experiment.threshold_kg,
    )
    return reference_outlook(experiment, limit_hour)


def _split_metadata(experiments: tuple[Experiment, ...]) -> dict:
    return {
        "cases": len(experiments),
        "first_experiment": experiments[0].id,
        "last_experiment": experiments[-1].id,
        "first_as_of": experiments[0].as_of.isoformat(),
        "last_as_of": experiments[-1].as_of.isoformat(),
    }


def train(
    artifact_path: Path,
    evaluation_path: Path,
    *,
    seed: int = SYNTHETIC_SEED,
    epochs: int = EPOCHS,
    training_count: int = TRAIN_EXPERIMENTS,
    validation_count: int = VALIDATION_EXPERIMENTS,
    test_count: int = TEST_EXPERIMENTS,
) -> dict:
    if min(epochs, training_count, validation_count, test_count) < 1:
        raise ValueError("at least one epoch and experiment per split are required")
    experiments = generate_experiments(training_count + validation_count + test_count, seed)
    validation_end = training_count + validation_count
    training = experiments[:training_count]
    validation = experiments[training_count:validation_end]
    test = experiments[validation_end:]
    mass, score = _examples(training)
    artifact = {
        "schema_version": 1,
        "source": "simulation",
        "mass": _fit(mass, binary=True, seed=seed, epochs=epochs),
        "score": _fit(score, binary=False, seed=seed + 1, epochs=epochs),
    }
    artifact_path.write_text(
        json.dumps(artifact, separators=(",", ":")) + "\n", encoding="utf-8"
    )
    model = load_model(artifact_path)

    def infer(experiment: Experiment) -> dict:
        return predict(
            model,
            as_of=experiment.as_of,
            threshold_kg=experiment.threshold_kg,
            readings=experiment.readings,
            hours=experiment.forecast,
        )

    report = {
        "source": model.source,
        "uncertainty": "unvalidated_on_real_snow",
        "model_version": model.version,
        "configuration": {
            "seed": seed,
            "epochs": epochs,
            "batch_size": BATCH_SIZE,
            "learning_rate": LEARNING_RATE,
            "mass_input_rows": len(mass[0]),
            "score_input_rows": len(score[0]),
            "forecast_horizon_hours": HORIZON,
            "hidden_widths": LAYERS[:-1],
            "numpy_version": np.__version__,
        },
        "splits": {
            "train": _split_metadata(training),
            "validation": _split_metadata(validation),
            "test": _split_metadata(test),
        },
        "validation": {"deep_learning": evaluate(validation, infer)},
        "test": {
            "deep_learning": evaluate(test, infer),
            "constant_mass_baseline": evaluate(test, _baseline),
        },
    }
    evaluation_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    return report


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--artifact", type=Path, required=True)
    parser.add_argument("--evaluation", type=Path, required=True)
    parser.add_argument("--seed", type=int, default=SYNTHETIC_SEED)
    parser.add_argument("--epochs", type=int, default=EPOCHS)
    parser.add_argument("--training-count", type=int, default=TRAIN_EXPERIMENTS)
    parser.add_argument("--validation-count", type=int, default=VALIDATION_EXPERIMENTS)
    parser.add_argument("--test-count", type=int, default=TEST_EXPERIMENTS)
    arguments = parser.parse_args()
    report = train(
        arguments.artifact,
        arguments.evaluation,
        seed=arguments.seed,
        epochs=arguments.epochs,
        training_count=arguments.training_count,
        validation_count=arguments.validation_count,
        test_count=arguments.test_count,
    )
    print(
        json.dumps(
            {"model_version": report["model_version"], "test": report["test"]}, indent=2
        )
    )


if __name__ == "__main__":
    main()
