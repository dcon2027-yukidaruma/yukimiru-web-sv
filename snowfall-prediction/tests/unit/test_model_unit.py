import json
from datetime import datetime, timedelta
from importlib.resources import files

import pytest

from snowfall_prediction.model import (
    HORIZON,
    JST,
    first_hour_at_limit,
    load_model,
    select_outlook,
    slots_within,
)
from snowfall_prediction.synthetic import generate_experiments
from snowfall_prediction.training import train


def test_slots_align_with_midnight_when_anchor_is_utc():
    anchor = datetime.fromisoformat("2025-12-31T23:00:00+00:00")
    slots = slots_within(anchor)

    assert slots[0].start == datetime(2026, 1, 1, 8, tzinfo=JST)
    assert slots[-1].end == datetime(2026, 1, 3, 16, tzinfo=JST)
    assert all(
        anchor <= slot.start < slot.end <= anchor + timedelta(hours=72) for slot in slots
    )
    assert all(
        slot.start.hour in (8, 12)
        and slot.end_hour
        == (slot.end - anchor).seconds // 3600 + (slot.end - anchor).days * 24
        for slot in slots
    )


@pytest.mark.parametrize(
    ("current", "future", "threshold", "expected"),
    [(0.6, (0.2, 0.1), 0.6, 0), (0.4, (0.5, 0.6, 0.1), 0.6, 2), (0.4, (0.5,), 0.6, None)],
)
def test_first_hour_at_limit_keeps_earliest_crossing(current, future, threshold, expected):
    assert (
        first_hour_at_limit(
            current_mass=current, future_masses=future, threshold_kg=threshold
        )
        == expected
    )


def test_slot_selection_uses_earliest_near_tie_and_weather_only_reference():
    first = {
        "start": "08:00",
        "end": "12:00",
        "score": 0.60,
        "gust": 4,
        "precipitation": 35,
        "before_limit": True,
    }
    second = {
        "start": "12:00",
        "end": "16:00",
        "score": 0.618,
        "gust": 3,
        "precipitation": 20,
        "before_limit": True,
    }

    recommendation = select_outlook(
        [first, second], already_reached=False, reaches_limit=True
    )
    assert recommendation["candidate"] == first

    outlook = select_outlook([first, second], already_reached=False, reaches_limit=False)
    assert outlook["candidate"] is None
    assert outlook["weather_reference"] == {
        "start": "12:00",
        "end": "16:00",
        "gust": 3,
        "precipitation": 20,
    }


@pytest.mark.parametrize("invalid", ["source", "layers", "dimensions", "nonfinite"])
def test_rejects_invalid_model_artifact(tmp_path, invalid):
    artifact = files("snowfall_prediction").joinpath("model_weights.json")
    payload = json.loads(artifact.read_bytes())
    if invalid == "source":
        payload["source"] = "measured"
    elif invalid == "layers":
        payload["mass"].pop()
    elif invalid == "dimensions":
        payload["mass"][0]["weight"][0].pop()
    else:
        payload["mass"][0]["bias"][0] = float("nan")
    invalid_path = tmp_path / "invalid.json"
    invalid_path.write_text(json.dumps(payload), encoding="utf-8")

    with pytest.raises(ValueError):
        load_model(invalid_path)


def test_synthetic_training_reproducibility_and_case_separation(tmp_path):
    artifacts = [tmp_path / "weights.json", tmp_path / "weights-repeat.json"]
    reports = [tmp_path / "evaluation.json", tmp_path / "evaluation-repeat.json"]
    options = {"epochs": 2, "training_count": 24, "validation_count": 20, "test_count": 20}

    for artifact, report in zip(artifacts, reports, strict=True):
        train(artifact, report, **options)

    assert artifacts[0].read_bytes() == artifacts[1].read_bytes()
    assert reports[0].read_bytes() == reports[1].read_bytes()

    data = json.loads(reports[0].read_bytes())
    assert data["source"] == "simulation"
    assert data["uncertainty"] == "unvalidated_on_real_snow"
    assert load_model(artifacts[0]).version == data["model_version"]

    splits = data["splits"]
    for earlier, later in (("train", "validation"), ("validation", "test")):
        latest = datetime.fromisoformat(splits[earlier]["last_as_of"])
        earliest = datetime.fromisoformat(splits[later]["first_as_of"])
        assert earliest - latest > timedelta(hours=HORIZON)
    assert data["test"]["deep_learning"]["cases"] == options["test_count"]


def test_experiments_are_reproducible_and_include_distinct_followup():
    cases = generate_experiments(3)
    assert cases == generate_experiments(3)
    assert len({case.id for case in cases}) == 3
    assert all(len(case.readings) == 10 for case in cases)
    assert all(len(case.observed_masses) == len(case.forecast) == HORIZON for case in cases)
    assert cases[0].forecast != cases[1].forecast


def test_training_requires_every_split(tmp_path):
    with pytest.raises(ValueError, match="at least one epoch and experiment per split"):
        train(tmp_path / "model.json", tmp_path / "evaluation.json", test_count=0)
