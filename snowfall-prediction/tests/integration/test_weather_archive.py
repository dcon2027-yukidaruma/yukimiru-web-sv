import json
import sqlite3
import sys
from contextlib import closing
from datetime import UTC, datetime, timedelta

import pytest
from archive_support import experiment, weather, weather_endpoint

from snowfall_prediction.archive import BODY_LIMIT, archive_forecast, capture, parse_time
from snowfall_prediction.archive import main as archive
from snowfall_prediction.pairing import main as pair


def test_weather_http_to_archived_training_rows(tmp_path, monkeypatch, capsys):
    now = datetime.now(UTC)
    anchor = now.replace(minute=0, second=0, microsecond=0) + timedelta(hours=1)
    db_path = tmp_path / "archive.db"
    fetched_at = now - timedelta(minutes=20)
    with weather_endpoint(weather(anchor, fetched_at=fetched_at)) as address:
        monkeypatch.setattr(
            sys,
            "argv",
            ["archive", "capture", "--weather-url", address, "--database", str(db_path)],
        )
        archive()
        assert json.loads(capsys.readouterr().out) == {"forecast_snapshot_added": True}
        assert not capture(address, db_path)
    with weather_endpoint({"status": "stale"}) as address:
        assert not capture(address, db_path)

    # A later archive can have an earlier fetched_at. The weather was still
    # unavailable to the experiment until the archive actually received it.
    newer = weather(anchor, fetched_at=now - timedelta(minutes=1), snowfall=1.5)
    assert archive_forecast(db_path, newer, anchor + timedelta(minutes=1))

    with closing(sqlite3.connect(db_path)) as db:
        oldest = db.execute("SELECT MIN(captured_at) FROM forecast").fetchone()[0]
    assert now <= parse_time(oldest) <= datetime.now(UTC)
    cases_file = tmp_path / "field-logs.jsonl"
    data = experiment(anchor)
    incomplete = experiment(anchor)
    incomplete["experiment_id"] = "incomplete"
    incomplete["observations"][-1]["snow_mass_kg"] = None
    disrupted = experiment(anchor)
    disrupted["experiment_id"] = "removal-recorded"
    disrupted["interventions"] = [{"at": (anchor + timedelta(hours=2)).isoformat()}]
    missing_readings = experiment(anchor)
    missing_readings["experiment_id"] = "incomplete-readings"
    missing_readings["observations"].pop(3)
    missing_forecast = experiment(anchor + timedelta(days=1))
    missing_forecast["experiment_id"] = "incomplete-forecast"
    records = (data, incomplete, disrupted, missing_readings, missing_forecast)
    cases_file.write_text(
        "".join(json.dumps(item) + "\n" for item in records),
        encoding="utf-8",
    )
    monkeypatch.setattr(
        sys,
        "argv",
        [
            "pairing",
            "--database",
            str(db_path),
            "--experiments",
            str(cases_file),
            "--validation-start",
            (anchor + timedelta(days=5)).isoformat(),
            "--test-start",
            (anchor + timedelta(days=9)).isoformat(),
            "--threshold-kg",
            "1.35",
        ],
    )
    pair()
    stdout, stderr = capsys.readouterr()
    sample = json.loads(stdout)
    assert json.loads(stderr) == {
        "intervention": 1,
        "missing_forecast": 1,
        "missing_history": 1,
        "missing_label": 1,
        "train": 1,
    }
    assert parse_time(sample["request"]["forecast"]["fetched_at"]) == fetched_at
    assert sample["request"]["forecast"]["hours"][-1]["snowfall_cm"] == 0.5
    assert len(sample["labels"]) == 72


def test_oversized_http_forecast_does_not_write_an_archive(tmp_path):
    path = tmp_path / "archive.db"
    with weather_endpoint(b"x" * (BODY_LIMIT + 1)) as address:
        with pytest.raises(ValueError, match="size limit"):
            capture(address, path)
    assert not path.exists()
