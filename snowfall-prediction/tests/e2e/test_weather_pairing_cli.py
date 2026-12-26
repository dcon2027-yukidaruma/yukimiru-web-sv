import json
import subprocess
import sys
from datetime import UTC, datetime, timedelta

from archive_support import experiment, weather, weather_endpoint


def run_module(name, *args):
    return subprocess.run(
        [sys.executable, "-m", f"snowfall_prediction.{name}", *map(str, args)],
        check=True,
        capture_output=True,
        text=True,
    )


def test_archival_and_pairing_commands(tmp_path):
    now = datetime.now(UTC)
    anchor = now.replace(minute=0, second=0, microsecond=0) + timedelta(hours=1)
    path = tmp_path / "forecasts.db"
    with weather_endpoint(weather(anchor, fetched_at=now - timedelta(minutes=1))) as url:
        arguments = ("capture", "--weather-url", url, "--database", path)
        assert json.loads(run_module("archive", *arguments).stdout)["forecast_snapshot_added"]
        assert not json.loads(run_module("archive", *arguments).stdout)[
            "forecast_snapshot_added"
        ]
    with weather_endpoint({"status": "unavailable"}) as url:
        unavailable = run_module(
            "archive", "capture", "--weather-url", url, "--database", path
        )
    assert not json.loads(unavailable.stdout)["forecast_snapshot_added"]

    measured = experiment(anchor)
    intervention = experiment(anchor)
    intervention["experiment_id"] = "plate-trial-02"
    intervention["interventions"] = [{"at": (anchor + timedelta(hours=48)).isoformat()}]
    missing_mass = experiment(anchor)
    missing_mass["experiment_id"] = "plate-trial-03"
    missing_mass["observations"][-1]["mass_calibrated"] = False
    after_archive = experiment(anchor + timedelta(days=10))
    after_archive["experiment_id"] = "plate-trial-04"
    missing_readings = experiment(anchor)
    missing_readings["experiment_id"] = "plate-trial-05"
    missing_readings["observations"].pop(1)
    logs = tmp_path / "field-logs.jsonl"
    records = (measured, intervention, missing_mass, after_archive, missing_readings)
    logs.write_text("".join(json.dumps(item) + "\n" for item in records), encoding="utf-8")
    validation_start = anchor + timedelta(days=4)
    test_start = anchor + timedelta(days=8)
    args = (
        "--database",
        path,
        "--experiments",
        logs,
        "--validation-start",
        validation_start.isoformat(),
        "--test-start",
        test_start.isoformat(),
        "--threshold-kg",
        "1.35",
    )
    paired = run_module("pairing", *args)
    assert json.loads(paired.stderr) == {
        "intervention": 1,
        "missing_label": 1,
        "missing_forecast": 1,
        "missing_history": 1,
        "train": 1,
    }
    sample = json.loads(paired.stdout)
    assert sample["request"]["experiment_id"] == "plate-trial-01"
    assert sample["request"]["source"] == "measured"
    assert sample["request"]["mass_calibrated"] is True
    assert len(sample["request"]["forecast"]["hours"]) == 72
    assert len(sample["labels"]) == 72
