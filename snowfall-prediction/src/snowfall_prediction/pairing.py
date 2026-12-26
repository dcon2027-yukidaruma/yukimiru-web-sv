"""Build measured training examples from contemporaneous forecasts and field logs."""

import argparse
import json
import sqlite3
import sys
from bisect import bisect_left, bisect_right
from collections import Counter
from collections.abc import Iterator
from contextlib import closing
from datetime import datetime, timedelta
from pathlib import Path

from snowfall_prediction.archive import HORIZON, forecast_at, is_number, parse_time, time_key

READING_FIELDS = (
    "distance_cm",
    "probe_temperature_c",
    "air_temperature_c",
    "humidity_percent",
    "snow_mass_kg",
)
MIN_SPACING = timedelta(seconds=67.5)
MAX_SPACING = timedelta(seconds=112.5)
LABEL_TOLERANCE = timedelta(seconds=60)
HOUR = timedelta(hours=1)


def experiment_split(
    start: datetime, end: datetime, validation_start: datetime, test_start: datetime
) -> str | None:
    if end < validation_start:
        return "train"
    if validation_start <= start and end < test_start:
        return "validation"
    if test_start <= start:
        return "test"
    return None


def latest_readings(rows: list[dict], times: list[datetime], anchor: datetime) -> list[dict]:
    end = bisect_right(times, anchor)
    start = bisect_left(times, anchor - 10 * MAX_SPACING, hi=end)
    available = [row for row in rows[start:end] if row["available_at"] <= anchor]
    selected = available[-10:]
    if len(selected) != 10 or anchor - selected[-1]["observed_at"] > MAX_SPACING:
        return []
    for newer, older in zip(selected[1:], selected[:-1], strict=True):
        if not MIN_SPACING <= newer["observed_at"] - older["observed_at"] <= MAX_SPACING:
            return []
    if any(not valid_input(row) for row in selected):
        return []
    return selected


def valid_mass(row: dict) -> bool:
    mass = row.get("snow_mass_kg")
    return row["mass_calibrated"] is True and is_number(mass) and 0 <= mass <= 15


def valid_input(row: dict) -> bool:
    if not valid_mass(row) or not all(is_number(row.get(field)) for field in READING_FIELDS):
        return False
    return (
        2 <= row["distance_cm"] <= 400
        and -55 <= row["probe_temperature_c"] <= 125
        and -40 <= row["air_temperature_c"] <= 80
        and 0 <= row["humidity_percent"] <= 100
    )


def hourly_labels(rows: list[dict], times: list[datetime], anchor: datetime) -> list[dict]:
    labels = []
    for ahead in range(1, HORIZON + 1):
        hour = anchor + ahead * HOUR
        right = bisect_right(times, hour)
        nearest = min(
            rows[max(0, right - 1) : right + 1],
            key=lambda row: abs(row["observed_at"] - hour),
        )
        if abs(nearest["observed_at"] - hour) > LABEL_TOLERANCE or not valid_mass(nearest):
            return []
        labels.append(
            {
                "ends_at": time_key(hour),
                "observed_at": time_key(nearest["observed_at"]),
                "snow_mass_kg": nearest["snow_mass_kg"],
            }
        )
    return labels


def pair_experiment(
    db: sqlite3.Connection,
    experiment: dict,
    *,
    validation_start: datetime,
    test_start: datetime,
    threshold_kg: float,
    counts: Counter,
) -> Iterator[dict]:
    start, end = (parse_time(experiment[key]) for key in ("starts_at", "ends_at"))
    identity = {
        key: experiment[key] for key in ("experiment_id", "device_id", "calibration_id")
    }
    if (
        not start < end
        or experiment["source"] != "measured"
        or not all(isinstance(value, str) and value.strip() for value in identity.values())
    ):
        raise ValueError(
            "expected a measured experiment with a valid interval and provenance"
        )
    split = experiment_split(start, end, validation_start, test_start)
    if split is None:
        counts["experiments_crossing_split"] += 1
        return

    rows = [
        {
            **row,
            "observed_at": parse_time(row["observed_at"]),
            "available_at": parse_time(row["available_at"]),
        }
        for row in experiment["observations"]
    ]
    times = [row["observed_at"] for row in rows]
    if any(row.get(key, value) != value for row in rows for key, value in identity.items()):
        raise ValueError("an observation does not match the experiment provenance")
    if any(not start <= row["observed_at"] <= min(end, row["available_at"]) for row in rows):
        raise ValueError(
            "observation is outside the experiment or available before observation"
        )
    if any(newer <= older for older, newer in zip(times[:-1], times[1:], strict=True)):
        raise ValueError("observations must be chronological and unique")
    interventions = sorted(parse_time(event["at"]) for event in experiment["interventions"])
    anchor = start.replace(minute=0, second=0, microsecond=0) + HOUR
    while anchor + HORIZON * HOUR + LABEL_TOLERANCE <= end:
        readings = latest_readings(rows, times, anchor)
        if not readings:
            counts["missing_history"] += 1
        elif any(
            readings[0]["observed_at"] <= at <= anchor + HORIZON * HOUR + LABEL_TOLERANCE
            for at in interventions
        ):
            counts["intervention"] += 1
        elif not (labels := hourly_labels(rows, times, anchor)):
            counts["missing_label"] += 1
        elif (forecast := forecast_at(db, anchor)) is None:
            counts["missing_forecast"] += 1
        else:
            counts[split] += 1
            yield {
                "split": split,
                "calibration_id": experiment["calibration_id"],
                "forecast_provenance": {
                    key: forecast[key]
                    for key in ("captured_at", "provider", "source_url", "location")
                },
                "request": {
                    "source": "measured",
                    "device_id": experiment["device_id"],
                    "experiment_id": experiment["experiment_id"],
                    "as_of": time_key(anchor),
                    "threshold_kg": threshold_kg,
                    "mass_calibrated": True,
                    "readings": [
                        {
                            "observed_at": time_key(row["observed_at"]),
                            **{key: row[key] for key in READING_FIELDS},
                        }
                        for row in readings
                    ],
                    "forecast": {key: forecast[key] for key in ("fetched_at", "hours")},
                },
                "labels": labels,
            }
        anchor += HOUR


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--database", required=True, type=Path)
    parser.add_argument("--experiments", required=True, type=Path)
    parser.add_argument("--validation-start", required=True, type=parse_time)
    parser.add_argument("--test-start", required=True, type=parse_time)
    parser.add_argument("--threshold-kg", required=True, type=float)
    args = parser.parse_args()
    if not args.database.is_file():
        parser.error("forecast database does not exist")
    if args.validation_start >= args.test_start:
        parser.error("validation must start before test")
    if not 0.01 <= args.threshold_kg <= 15:
        parser.error("threshold must be between 0.01 and 15 kg")

    counts: Counter = Counter()
    seen = set()
    read_only = f"{args.database.resolve().as_uri()}?mode=ro"
    with (
        closing(sqlite3.connect(read_only, uri=True)) as db,
        args.experiments.open(encoding="utf-8") as logs,
    ):
        for line in logs:
            experiment = json.loads(line)
            experiment_id = experiment["experiment_id"]
            if experiment_id in seen:
                raise ValueError(f"duplicate experiment ID: {experiment_id}")
            seen.add(experiment_id)
            for example in pair_experiment(
                db,
                experiment,
                validation_start=args.validation_start,
                test_start=args.test_start,
                threshold_kg=args.threshold_kg,
                counts=counts,
            ):
                print(json.dumps(example, allow_nan=False))
    print(json.dumps(counts, sort_keys=True), file=sys.stderr)


if __name__ == "__main__":
    main()
