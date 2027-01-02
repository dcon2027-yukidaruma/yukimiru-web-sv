import json
import sqlite3
import sys
from collections import Counter
from contextlib import closing
from datetime import UTC, datetime, timedelta
from io import BytesIO

import pytest
from archive_support import ANCHOR, experiment, weather

from snowfall_prediction import archive, pairing
from snowfall_prediction.archive import archive_forecast, forecast_at, is_number, parse_time
from snowfall_prediction.pairing import (
    MAX_SPACING,
    experiment_split,
    latest_readings,
    pair_experiment,
)


@pytest.mark.parametrize("invalid", (None, "x", "2026-12-22T06:00:00"))
def test_reject_incomplete_time(invalid):
    with pytest.raises(ValueError):
        parse_time(invalid)


@pytest.mark.parametrize("value", (None, True, "1", float("nan"), float("inf"), 10**400))
def test_missing_or_non_finite_numbers_are_distinct_from_zero(value):
    assert not is_number(value)
    assert is_number(0)


def test_forecast_vintage_must_be_fetched_and_captured_by_anchor(tmp_path):
    db_path = tmp_path / "forecasts.db"
    earlier_capture = ANCHOR - timedelta(minutes=3)
    assert archive_forecast(db_path, weather(), earlier_capture)
    assert not archive_forecast(db_path, weather(snowfall=3), earlier_capture)
    newer = weather(fetched_at=ANCHOR - timedelta(minutes=2), snowfall=4)
    assert archive_forecast(db_path, newer, ANCHOR + timedelta(minutes=1))

    with closing(sqlite3.connect(db_path)) as db:
        forecast = forecast_at(db, ANCHOR)
        assert forecast is not None
        assert parse_time(forecast["captured_at"]) == earlier_capture
        assert len(forecast["hours"]) == 72
        assert all(hour["snowfall_cm"] == 0.5 for hour in forecast["hours"])
        assert forecast_at(db, ANCHOR - timedelta(hours=1)) is None
        assert forecast_at(db, ANCHOR + timedelta(hours=8)) is None


@pytest.mark.parametrize(
    "variant", ("gap", "missing_value", "negative_value", "invalid_probability", "too_hot")
)
def test_incomplete_weather_is_not_filled(tmp_path, variant):
    data = weather()
    if variant == "gap":
        data["later_hours"].pop()
    if variant == "missing_value":
        data["later_hours"][-1]["snowfall_cm"] = None
    if variant == "negative_value":
        data["later_hours"][-1]["wind_gust_m_s"] = -1
    if variant == "invalid_probability":
        data["later_hours"][-1]["precipitation_probability_percent"] = 101
    if variant == "too_hot":
        data["later_hours"][-1]["temperature_c"] = 101
    path = tmp_path / "forecasts.db"
    archive_forecast(path, data, ANCHOR)
    with closing(sqlite3.connect(path)) as db:
        assert forecast_at(db, ANCHOR) is None


def test_duplicate_and_impossible_vintages_are_not_archived(tmp_path):
    path = tmp_path / "train.db"
    assert not archive_forecast(path, {"status": "stale"}, ANCHOR)
    bad = weather()
    bad["later_hours"].append(bad["hours"][0])
    with pytest.raises(ValueError, match="duplicate"):
        archive_forecast(path, bad, ANCHOR)
    with pytest.raises(ValueError, match="precede capture"):
        archive_forecast(path, weather(fetched_at=ANCHOR), ANCHOR - timedelta(minutes=2))
    assert not path.exists()


@pytest.mark.parametrize(
    ("variant", "exclusion"),
    (
        ("removed", "intervention"),
        ("late_sensor", "missing_history"),
        ("irregular_readings", "missing_history"),
        ("bad_sensor", "missing_history"),
        ("enclosure_only", "missing_history"),
        ("impossible_sensor_value", "missing_history"),
        ("missing_mass_label", "missing_label"),
        ("uncalibrated_mass_label", "missing_label"),
        ("late_label", "missing_label"),
        ("future_forecast", "missing_forecast"),
        ("cross_split", "experiments_crossing_split"),
    ),
)
def test_experiment_pair_exclusions(tmp_path, variant, exclusion):
    data = experiment(label_offset=61 if variant == "late_label" else 0)
    validation_start = ANCHOR + timedelta(days=4)
    capture = ANCHOR - timedelta(minutes=3)
    if variant == "removed":
        data["interventions"] = [{"at": (ANCHOR + timedelta(hours=18)).isoformat()}]
    if variant == "late_sensor":
        data["observations"][3]["available_at"] = (ANCHOR + timedelta(seconds=5)).isoformat()
    if variant == "irregular_readings":
        shifted = (ANCHOR - timedelta(seconds=490)).isoformat()
        data["observations"][3].update(observed_at=shifted, available_at=shifted)
    if variant == "bad_sensor":
        data["observations"][3]["distance_cm"] = None
    if variant == "enclosure_only":
        # A valid probe cannot replace missing outdoor temperature and humidity.
        data["observations"][3].update(air_temperature_c=None, humidity_percent=None)
    if variant == "impossible_sensor_value":
        data["observations"][3]["humidity_percent"] = 101
    if variant == "missing_mass_label":
        data["observations"][22]["snow_mass_kg"] = None
    if variant == "uncalibrated_mass_label":
        data["observations"][22]["mass_calibrated"] = False
    if variant == "future_forecast":
        capture = ANCHOR + timedelta(seconds=1)
    if variant == "cross_split":
        validation_start = ANCHOR + timedelta(days=1)
    if variant == "late_label":
        data["ends_at"] = (ANCHOR + timedelta(hours=72, seconds=61)).isoformat()
    path = tmp_path / "forecast.db"
    archive_forecast(path, weather(), capture)
    counts: Counter = Counter()
    with closing(sqlite3.connect(path)) as db:
        examples = list(
            pair_experiment(
                db,
                data,
                validation_start=validation_start,
                test_start=ANCHOR + timedelta(days=10),
                threshold_kg=1.35,
                counts=counts,
            )
        )
    assert examples == []
    assert counts == {exclusion: 1}


def test_group_split_has_no_overlapping_label_windows():
    train_start = ANCHOR - timedelta(days=10)
    train_end = ANCHOR - timedelta(seconds=1)
    validation = ANCHOR
    test = ANCHOR + timedelta(days=4)
    assert experiment_split(train_start, train_end, validation, test) == "train"
    assert experiment_split(train_start, validation, validation, test) is None
    assert (
        experiment_split(validation, test - timedelta(seconds=1), validation, test)
        == "validation"
    )
    assert experiment_split(validation, test, validation, test) is None
    assert experiment_split(test, test + timedelta(days=4), validation, test) == "test"


def test_latest_readings_accept_maximum_interval_and_age():
    times = [ANCHOR - step * MAX_SPACING for step in range(10, 0, -1)]
    sample = experiment()["observations"][0]
    rows = [{**sample, "observed_at": at, "available_at": at} for at in times]
    assert latest_readings(rows, times, ANCHOR) == rows


def test_valid_pair_uses_forecast_and_observation_provenance(tmp_path):
    path = tmp_path / "weather.db"
    archive_forecast(path, weather(), ANCHOR)
    data = experiment(label_offset=60)
    data["observations"][-1]["available_at"] = (ANCHOR + timedelta(days=4)).isoformat()
    with closing(sqlite3.connect(path)) as db:
        (example,) = pair_experiment(
            db,
            data,
            validation_start=ANCHOR + timedelta(days=4),
            test_start=ANCHOR + timedelta(days=10),
            threshold_kg=1.35,
            counts=Counter(),
        )
    assert example["calibration_id"] == "plate-calibration-01"
    assert example["split"] == "train"
    assert example["forecast_provenance"]["provider"] == "Open-Meteo"
    assert len(example["request"]["readings"]) == 10
    assert len(example["labels"]) == 72
    assert example["request"]["source"] == "measured"
    assert example["request"]["threshold_kg"] == 1.35
    assert example["labels"][-1]["ends_at"] == "2026-12-24T21:00:00.000000+00:00"
    assert example["labels"][-1]["observed_at"] == "2026-12-24T21:01:00.000000+00:00"
    assert ANCHOR.tzinfo == UTC
    assert isinstance(parse_time(example["request"]["as_of"]), datetime)


def test_archive_cli_passes_weather_request_and_database(tmp_path, monkeypatch, capsys):
    url = "https://weather.example/api/v1/weather"
    path = tmp_path / "forecast archive.db"
    fetched_at = datetime.now(UTC) - timedelta(minutes=2)
    data = json.dumps(weather(fetched_at=fetched_at)).encode()

    def open_fixture(request, *, timeout):
        assert request.full_url == url
        assert request.get_header("Accept") == "application/json"
        assert timeout == 10
        return BytesIO(data)

    monkeypatch.setattr(archive, "urlopen", open_fixture)
    monkeypatch.setattr(
        sys,
        "argv",
        ["archive", "capture", "--weather-url", url, "--database", str(path)],
    )
    archive.main()
    assert json.loads(capsys.readouterr().out) == {"forecast_snapshot_added": True}
    assert path.is_file()


def test_pairing_rejects_duplicate_experiment_ids(tmp_path, monkeypatch):
    path = tmp_path / "forecast archive.db"
    archive_forecast(path, weather(), ANCHOR)
    field_log = tmp_path / "field-log.jsonl"
    field_log.write_text((json.dumps(experiment()) + "\n") * 2, encoding="utf-8")
    monkeypatch.setattr(
        sys,
        "argv",
        [
            "pairing",
            "--database",
            str(path),
            "--experiments",
            str(field_log),
            "--validation-start",
            (ANCHOR + timedelta(days=4)).isoformat(),
            "--test-start",
            (ANCHOR + timedelta(days=10)).isoformat(),
            "--threshold-kg",
            "1.35",
        ],
    )
    with pytest.raises(ValueError, match="duplicate experiment ID"):
        pairing.main()


def test_pairing_rejects_mixed_device_logs(tmp_path):
    path = tmp_path / "forecasts.db"
    archive_forecast(path, weather(), ANCHOR)
    mixed = experiment()
    mixed["observations"][0]["device_id"] = "other-roof"
    with closing(sqlite3.connect(path)) as db:
        with pytest.raises(ValueError, match="experiment provenance"):
            list(
                pair_experiment(
                    db,
                    mixed,
                    validation_start=ANCHOR + timedelta(days=4),
                    test_start=ANCHOR + timedelta(days=10),
                    threshold_kg=1.35,
                    counts=Counter(),
                )
            )
