"""CPU inference for the synthetic snow-removal recommendation model."""

from __future__ import annotations

import json
from collections.abc import Sequence
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from hashlib import sha256
from importlib.resources import files
from math import exp, isfinite
from pathlib import Path
from statistics import fmean

JST = timezone(timedelta(hours=9))
HORIZON = 72
SLOT_DURATION = 4
SCORE_TIE = 0.02
MASS_FEATURES = 6
SCORE_FEATURES = 20
LAYERS = (24, 12, 1)
Reading = tuple[float, float, float, float, float]
WeatherHour = tuple[float, float, float, float]
Vector = tuple[float, ...]


@dataclass(frozen=True)
class Layer:
    weight: tuple[Vector, ...]
    bias: Vector


@dataclass(frozen=True)
class Model:
    version: str
    source: str
    mass_layers: tuple[Layer, ...]
    score_layers: tuple[Layer, ...]


@dataclass(frozen=True)
class Slot:
    start: datetime
    end: datetime
    end_hour: int


def _load_layers(data: list[dict], input_size: int) -> tuple[Layer, ...]:
    if len(data) != len(LAYERS):
        raise ValueError("invalid number of model layers")
    layers = []
    for raw, output_size in zip(data, LAYERS, strict=True):
        layer = Layer(tuple(tuple(row) for row in raw["weight"]), tuple(raw["bias"]))
        if (
            len(layer.weight) != output_size
            or len(layer.bias) != output_size
            or not all(len(row) == input_size for row in layer.weight)
            or not all(isfinite(value) for row in layer.weight for value in row)
            or not all(map(isfinite, layer.bias))
        ):
            raise ValueError("invalid model weights")
        layers.append(layer)
        input_size = output_size
    return tuple(layers)


def load_model(path: Path | None = None) -> Model:
    """Load the checked-in synthetic model or an identically structured training export."""
    resource = files(__package__).joinpath("model_weights.json") if path is None else path
    content = resource.read_bytes()
    data = json.loads(content)
    if data["schema_version"] != 1 or data["source"] != "simulation":
        raise ValueError("unsupported model artifact")
    fingerprint = sha256(content).hexdigest()[:12]
    return Model(
        version=f"snow-removal-v1-{fingerprint}",
        source=data["source"],
        mass_layers=_load_layers(data["mass"], MASS_FEATURES),
        score_layers=_load_layers(data["score"], SCORE_FEATURES),
    )


def _network(layers: tuple[Layer, ...], features: Vector) -> float:
    values = features
    for layer in layers[:-1]:
        values = tuple(
            max(
                0.0,
                sum(weight * value for weight, value in zip(row, values, strict=True)) + bias,
            )
            for row, bias in zip(layer.weight, layer.bias, strict=True)
        )
    layer = layers[-1]
    return (
        sum(weight * value for weight, value in zip(layer.weight[0], values, strict=True))
        + layer.bias[0]
    )


def _probability(logit: float) -> float:
    return 1 / (1 + exp(-max(-60.0, min(60.0, logit))))


def slots_within(as_of: datetime) -> tuple[Slot, ...]:
    """Return full 08:00–12:00 and 12:00–16:00 JST slots within [t, t+72h]."""
    anchor = as_of.astimezone(JST)
    midnight = anchor.replace(hour=0, minute=0, second=0, microsecond=0)
    horizon = anchor + timedelta(hours=HORIZON)
    slots = []
    for day in range(4):
        for hour in (8, 12):
            start = midnight + timedelta(days=day, hours=hour)
            end = start + timedelta(hours=SLOT_DURATION)
            if anchor <= start and end <= horizon:
                slots.append(Slot(start, end, int((end - anchor).total_seconds() / 3600)))
    return tuple(slots)


def first_hour_at_limit(
    *, current_mass: float, future_masses: Sequence[float], threshold_kg: float
) -> int | None:
    """Find the first hourly observation at or above the mass guideline."""
    if current_mass >= threshold_kg:
        return 0
    return next(
        (hour for hour, mass in enumerate(future_masses, start=1) if mass >= threshold_kg),
        None,
    )


def mass_features(
    readings: Sequence[Reading],
    hours: Sequence[WeatherHour],
    threshold_kg: float,
) -> Vector:
    """Summarize the ten observations and forecast up to a specified endpoint."""
    snowfall = 0.0
    warming = 0.0
    nominal_gain = 0.0
    max_nominal_gain = 0.0
    for snow, temperature, _, _ in hours:
        snowfall += snow
        warm = max(0, temperature)
        warming += warm
        nominal_gain += 0.034 * snow - 0.006 * warm
        max_nominal_gain = max(max_nominal_gain, nominal_gain)
    history = tuple(zip(*readings, strict=True))
    distance, probe, air, humidity, _ = map(fmean, history)
    mass = readings[-1][4]
    midpoint = len(readings) // 2
    trends = tuple(fmean(values[midpoint:]) - fmean(values[:midpoint]) for values in history)
    return (
        (threshold_kg - mass - max_nominal_gain) / 0.5,
        (threshold_kg - mass) / 2,
        max_nominal_gain,
        snowfall / 40,
        warming / 180,
        len(hours) / HORIZON,
        distance / 100,
        probe / 15,
        air / 15,
        humidity / 100,
        mass / 3,
        trends[0] / 3,
        trends[1] / 3,
        trends[2] / 3,
        trends[3] / 35,
        trends[4] / 0.15,
    )


def weather_conditions(hours: Sequence[WeatherHour]) -> tuple[float, float]:
    return max(hour[2] for hour in hours), max(hour[3] for hour in hours)


def weather_features(hours: Sequence[WeatherHour]) -> Vector:
    gust, precipitation = weather_conditions(hours)
    return (
        gust / 20,
        precipitation / 100,
        sum(hour[0] for hour in hours) / 10,
        sum(hour[1] for hour in hours) / (len(hours) * 15),
    )


def weather_target(gust: float, precipitation: float) -> float:
    """Synthetic label for pleasant forecast conditions in a slot."""
    return max(0.0, 1.0 - 0.5 * (gust / 10 + precipitation / 100))


def _select_slot(slots: list[dict], score_tie: float) -> dict:
    best = max(slot["score"] for slot in slots)
    return next(slot for slot in slots if best - slot["score"] <= score_tie)


def select_outlook(
    slots: list[dict],
    *,
    already_reached: bool,
    reaches_limit: bool,
    score_tie: float = SCORE_TIE,
) -> dict:
    """Use the same selection policy for inference, labels, and baseline."""
    candidate = None
    weather_reference = None
    reason = None
    if already_reached:
        status = "already_reached"
        reason = "current_mass_at_or_above_threshold"
        slots = []
    elif not reaches_limit:
        status = "not_reached"
        if slots:
            mild = min(
                slots, key=lambda slot: slot["gust"] / 10 + slot["precipitation"] / 100
            )
            weather_reference = {
                key: mild[key] for key in ("start", "end", "gust", "precipitation")
            }
    elif eligible := [slot for slot in slots if slot["before_limit"]]:
        status = "candidate"
        candidate = _select_slot(eligible, score_tie)
    else:
        status = "no_slot"
        reason = "no_complete_slot_before_threshold"
    return {
        "status": status,
        "reason": reason,
        "candidate": candidate,
        "weather_reference": weather_reference,
        "slots": slots,
    }


def slot_result(
    slot: Slot, hours: Sequence[WeatherHour], score: float, before_limit: bool
) -> dict:
    gust, precipitation = weather_conditions(hours)
    return {
        "start": slot.start.isoformat(),
        "end": slot.end.isoformat(),
        "end_hour": slot.end_hour,
        "score": round(score, 6),
        "gust": gust,
        "precipitation": precipitation,
        "before_limit": before_limit,
    }


def predict(
    model: Model,
    *,
    as_of: datetime,
    threshold_kg: float,
    readings: Sequence[Reading],
    hours: Sequence[WeatherHour],
) -> dict:
    """Score slots directly and gate them using the auxiliary guideline model."""
    already_reached = readings[-1][4] >= threshold_kg
    if already_reached:
        return select_outlook([], already_reached=True, reaches_limit=True)
    reach_probability = 0.0
    results = []
    for slot in slots_within(as_of):
        hourly_weather = hours[slot.end_hour - SLOT_DURATION : slot.end_hour]
        through_slot = mass_features(readings, hours[: slot.end_hour], threshold_kg)
        score = _network(model.score_layers, through_slot + weather_features(hourly_weather))
        reach_probability = max(
            reach_probability,
            _probability(_network(model.mass_layers, through_slot[:MASS_FEATURES])),
        )
        results.append(
            slot_result(
                slot, hourly_weather, max(0.0, min(1.0, score)), reach_probability < 0.5
            )
        )
    through_horizon = mass_features(readings, hours, threshold_kg)
    final_probability = _probability(
        _network(model.mass_layers, through_horizon[:MASS_FEATURES])
    )
    return select_outlook(
        results,
        already_reached=False,
        reaches_limit=max(reach_probability, final_probability) >= 0.5,
    )
