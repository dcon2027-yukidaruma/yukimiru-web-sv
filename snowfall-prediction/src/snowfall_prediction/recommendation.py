import re
from datetime import datetime, timedelta

from .demo import JST, demo_payload
from .model import Model, predict

UNCERTAINTY = "unvalidated_on_real_snow"
FORECAST_MAX_AGE = timedelta(hours=6)
LATEST_MAX_AGE = timedelta(seconds=112.5)
DEVICE_ID = re.compile(r"[a-zA-Z0-9._-]{1,64}")
RFC3339 = re.compile(
    r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}"
    r"(?:\.[0-9]+)?(?:Z|[+-][0-9]{2}:[0-5][0-9])"
)

# Numeric bounds reject impossible values and constrain magnitude before model inputs.
READING_FIELDS = (
    ("distance_cm", 2, 400),
    ("probe_temperature_c", -55, 125),
    ("air_temperature_c", -40, 80),
    ("humidity_percent", 0, 100),
    ("snow_mass_kg", 0, 15),
)
FORECAST_FIELDS = (
    ("snowfall_cm", 0, 1000),
    ("temperature_c", -100, 100),
    ("wind_gust_mps", 0, 150),
    ("precipitation_probability_percent", 0, 100),
)


class InvalidRequest(ValueError):
    """Mandatory request metadata is invalid."""


def timestamp(value: object) -> datetime | None:
    if not isinstance(value, str) or not RFC3339.fullmatch(value):
        return None
    try:
        return datetime.fromisoformat(value)
    except ValueError:
        return None


def number(value: object, minimum: float, maximum: float) -> float | None:
    if type(value) in (float, int) and minimum <= value <= maximum:
        return float(value)
    return None


def metadata(payload: dict) -> tuple[str, datetime, float]:
    device = payload.get("device_id")
    if not isinstance(device, str) or not DEVICE_ID.fullmatch(device):
        raise InvalidRequest("invalid_device_id")
    as_of = timestamp(payload.get("as_of"))
    if as_of is None:
        raise InvalidRequest("invalid_as_of")
    try:
        as_of = as_of.astimezone(JST)
        as_of - FORECAST_MAX_AGE
        as_of + timedelta(days=4)
    except OverflowError as exc:
        raise InvalidRequest("invalid_as_of") from exc
    if as_of.minute or as_of.second or as_of.microsecond:
        raise InvalidRequest("invalid_as_of")
    threshold = number(payload.get("threshold_kg"), 0.01, 15)
    if threshold is None:
        raise InvalidRequest("invalid_threshold_kg")
    return device, as_of, threshold


def demo(model: Model, payload: dict) -> dict:
    return recommendation(model, demo_payload(*metadata(payload)))


def recommendation(model: Model, payload: dict) -> dict:
    device, as_of, threshold = metadata(payload)
    source = payload.get("source")
    if source not in ("simulation", "measured"):
        raise InvalidRequest("invalid_source")
    experiment = payload.get("experiment_id")
    readings = payload.get("readings")
    readings = readings if isinstance(readings, list) else []
    available_latest = latest_reading(
        readings, device, experiment, as_of if source == "simulation" else None
    )
    response = {
        "source": source,
        "model_source": model.source,
        "model_version": model.version,
        "device_id": device,
        "as_of": as_of.isoformat(),
        "threshold_kg": threshold,
        "uncertainty": UNCERTAINTY,
        "status": "unavailable",
        "reason": "missing_or_invalid_reading",
        "latest": available_latest,
        "candidate": None,
        "weather_reference": None,
        "slots": [],
    }
    if available_latest is None:
        return response
    if payload.get("mass_calibrated") is not True:
        available_latest["snow_mass_kg"] = None
        response["reason"] = "uncalibrated_mass"
        return response
    if source == "measured":
        response["reason"] = UNCERTAINTY
        return response
    if not isinstance(experiment, str) or not experiment.strip():
        return response
    reading_values, failure = validate_readings(readings, as_of, device, experiment)
    if failure:
        response["reason"] = failure
        return response
    forecast_values, failure = validate_forecast(payload.get("forecast"), as_of)
    if failure:
        response["reason"] = failure
        return response
    response.update(
        predict(
            model,
            as_of=as_of,
            threshold_kg=threshold,
            readings=reading_values,
            hours=forecast_values,
        )
    )
    return response


def same_group(reading: dict, device: str, experiment: object) -> bool:
    return (
        reading.get("device_id", device) == device
        and reading.get("experiment_id", experiment) == experiment
    )


def latest_reading(
    readings: list, device: str, experiment: object, no_later_than: datetime | None
) -> dict | None:
    latest_time = None
    latest = None
    for reading in readings:
        if not isinstance(reading, dict) or not same_group(reading, device, experiment):
            continue
        time = timestamp(reading.get("observed_at"))
        if time is None or (no_later_than is not None and time > no_later_than):
            continue
        if latest_time is None or time >= latest_time:
            latest_time, latest = time, reading
    if latest is None:
        return None
    return {
        "observed_at": latest_time.isoformat(),
        **{
            field: number(latest.get(field), minimum, maximum)
            for field, minimum, maximum in READING_FIELDS
        },
    }


def validate_readings(readings: list, as_of: datetime, device: str, experiment: str):
    invalid = [], "missing_or_invalid_reading"
    if len(readings) != 10:
        return invalid
    result = []
    previous = None
    for reading in readings:
        if not isinstance(reading, dict):
            return invalid
        time = timestamp(reading.get("observed_at"))
        if time is None or time > as_of or not same_group(reading, device, experiment):
            return invalid
        values = tuple(
            number(reading.get(field), lower, upper) for field, lower, upper in READING_FIELDS
        )
        if None in values:
            return invalid
        if previous is not None and not 67.5 <= (time - previous).total_seconds() <= 112.5:
            return [], "invalid_reading_interval"
        result.append(values)
        previous = time
    if as_of - previous > LATEST_MAX_AGE:
        return [], "stale_readings"
    return result, None


def validate_forecast(forecast: object, as_of: datetime):
    invalid = [], "missing_or_invalid_forecast"
    if not isinstance(forecast, dict):
        return invalid
    fetched_at = timestamp(forecast.get("fetched_at"))
    hours = forecast.get("hours")
    if fetched_at is None or not isinstance(hours, list) or len(hours) != 72:
        return invalid
    if fetched_at > as_of:
        return [], "future_forecast"
    if as_of - fetched_at > FORECAST_MAX_AGE:
        return [], "stale_forecast"
    result = []
    for step, hour in enumerate(hours, 1):
        if not isinstance(hour, dict):
            return invalid
        if timestamp(hour.get("ends_at")) != as_of + timedelta(hours=step):
            return invalid
        values = tuple(
            number(hour.get(field), lower, upper) for field, lower, upper in FORECAST_FIELDS
        )
        if None in values:
            return invalid
        result.append(values)
    return result, None
