"""Archive the forecast actually available to the experiment at each hour."""

import argparse
import json
import sqlite3
from contextlib import closing
from datetime import UTC, datetime, timedelta
from pathlib import Path
from sys import float_info
from typing import Any
from urllib.request import Request, urlopen

FORECAST_MAX_AGE = timedelta(hours=6)
HORIZON = 72
BODY_LIMIT = 256 * 1024
# Upstream field, model field, and inclusive bounds from the Go weather API.
WEATHER_FIELDS = (
    ("snowfall_cm", "snowfall_cm", 0, 1000),
    ("temperature_c", "temperature_c", -100, 100),
    ("wind_gust_m_s", "wind_gust_mps", 0, 150),
    ("precipitation_probability_percent", "precipitation_probability_percent", 0, 100),
)


def parse_time(value: str) -> datetime:
    if not isinstance(value, str):
        raise ValueError("expected a timestamp string")
    stamp = datetime.fromisoformat(value)
    if stamp.utcoffset() is None:
        raise ValueError("timestamp must include a UTC offset")
    return stamp.astimezone(UTC)


def time_key(stamp: datetime) -> str:
    if stamp.utcoffset() is None:
        raise ValueError("timestamp must include a UTC offset")
    return stamp.astimezone(UTC).isoformat(timespec="microseconds")


def is_number(value: Any) -> bool:
    return type(value) in (int, float) and -float_info.max <= value <= float_info.max


def valid_weather_values(values: dict) -> bool:
    return all(
        is_number(values[name]) and lower <= values[name] <= upper
        for _, name, lower, upper in WEATHER_FIELDS
    )


def archive_forecast(path: Path, payload: dict, captured_at: datetime) -> bool:
    if payload["status"] != "fresh":
        return False
    fetched_at = parse_time(payload["fetched_at"])
    if not timedelta() <= captured_at - fetched_at <= FORECAST_MAX_AGE:
        raise ValueError("forecast fetch time must precede capture and be recent")

    by_time = {}
    for row in payload["hours"] + payload["later_hours"]:
        ends_at = time_key(parse_time(row["time"]))
        if ends_at in by_time:
            raise ValueError("duplicate forecast hour")
        by_time[ends_at] = {name: row[key] for key, name, _, _ in WEATHER_FIELDS}
    snapshot = {key: payload[key] for key in ("provider", "source_url", "location")}
    snapshot["hours"] = by_time

    with closing(sqlite3.connect(path)) as db, db:
        db.execute(
            """CREATE TABLE IF NOT EXISTS forecast (
                fetched_at TEXT PRIMARY KEY,
                captured_at TEXT NOT NULL,
                snapshot TEXT NOT NULL
            )"""
        )
        result = db.execute(
            """INSERT INTO forecast (fetched_at, captured_at, snapshot) VALUES (?, ?, ?)
                ON CONFLICT(fetched_at) DO NOTHING""",
            (
                time_key(fetched_at),
                time_key(captured_at),
                json.dumps(snapshot, allow_nan=False),
            ),
        )
        return result.rowcount == 1


def forecast_at(db: sqlite3.Connection, anchor: datetime) -> dict | None:
    row = db.execute(
        """SELECT fetched_at, captured_at, snapshot FROM forecast
            WHERE captured_at <= ? AND fetched_at >= ? AND fetched_at <= ?
            ORDER BY fetched_at DESC LIMIT 1""",
        (time_key(anchor), time_key(anchor - FORECAST_MAX_AGE), time_key(anchor)),
    ).fetchone()
    if row is None:
        return None

    fetched_at, captured_at, encoded = row
    snapshot = json.loads(encoded)
    hours = []
    for offset in range(1, HORIZON + 1):
        ends_at = time_key(anchor + timedelta(hours=offset))
        values = snapshot["hours"].get(ends_at)
        if values is None or not valid_weather_values(values):
            return None
        hours.append({"ends_at": ends_at, **values})
    snapshot["hours"] = hours
    return {"fetched_at": fetched_at, "captured_at": captured_at, **snapshot}


def capture(weather_url: str, path: Path) -> bool:
    request = Request(weather_url, headers={"Accept": "application/json"})
    with urlopen(request, timeout=10) as response:
        body = response.read(BODY_LIMIT + 1)
    if len(body) > BODY_LIMIT:
        raise ValueError("weather response exceeds the size limit")
    return archive_forecast(path, json.loads(body), datetime.now(UTC))


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    capture_parser = parser.add_subparsers(dest="command", required=True).add_parser(
        "capture"
    )
    capture_parser.add_argument("--weather-url", required=True)
    capture_parser.add_argument("--database", required=True, type=Path)
    args = parser.parse_args()
    inserted = capture(args.weather_url, args.database)
    print(json.dumps({"forecast_snapshot_added": inserted}))


if __name__ == "__main__":
    main()
