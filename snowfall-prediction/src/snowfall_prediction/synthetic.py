"""Independent synthetic experiments for snow-removal training and evaluation."""

from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime, timedelta
from random import Random

from .model import (
    HORIZON,
    JST,
    SLOT_DURATION,
    Reading,
    WeatherHour,
    first_hour_at_limit,
    select_outlook,
    slot_result,
    slots_within,
    weather_conditions,
    weather_target,
)

SYNTHETIC_SEED = 61362
SYNTHETIC_START = datetime(2025, 1, 1, 0, tzinfo=JST)
TRAIN_EXPERIMENTS = 1000
TEST_EXPERIMENTS = 200


@dataclass(frozen=True)
class Experiment:
    id: str
    as_of: datetime
    threshold_kg: float
    readings: tuple[Reading, ...]
    forecast: tuple[WeatherHour, ...]
    observed_masses: tuple[float, ...]

    @property
    def limit_hour(self) -> int | None:
        return first_hour_at_limit(
            current_mass=self.readings[-1][4],
            future_masses=self.observed_masses,
            threshold_kg=self.threshold_kg,
        )


def _readings(random: Random, mass: float, temperature: float) -> tuple[Reading, ...]:
    distance = 92 - 3.5 * mass
    initial_humidity = random.uniform(65, 94)
    mass_delta = random.uniform(-0.003, 0.004)
    return tuple(
        (
            round(max(0, random.gauss(distance + mass_delta * offset, 0.4)), 3),
            round(random.gauss(temperature + 0.8, 0.3), 3),
            round(random.gauss(temperature, 0.4), 3),
            round(min(100, max(0, random.gauss(initial_humidity, 4))), 3),
            round(max(0, mass + mass_delta * offset), 5),
        )
        for offset in range(-9, 1)
    )


def _interval_weather(random: Random, base_temperature: float) -> tuple[WeatherHour, ...]:
    intervals = []
    for _ in range(HORIZON // SLOT_DURATION):
        storm = random.random() < 0.52
        storm_snow = random.uniform(0.1, 2.2) if storm else 0
        temperature = random.gauss(base_temperature, 2)
        gust = random.uniform(4, 10) if storm else random.uniform(1, 8)
        precipitation = random.uniform(55, 100) if storm else random.uniform(0, 45)
        for _ in range(SLOT_DURATION):
            snow = max(0, storm_snow + random.gauss(0, 0.17)) if storm else 0
            intervals.append(
                (
                    round(snow, 3),
                    round(random.gauss(temperature, 0.7), 3),
                    round(min(10, max(1, random.gauss(gust, 0.5))), 3),
                    round(min(100, max(0, random.gauss(precipitation, 3))), 3),
                )
            )
    return tuple(intervals)


def _observed_masses(
    random: Random, mass: float, forecast: tuple[WeatherHour, ...]
) -> tuple[float, ...]:
    snow_rate = random.uniform(0.028, 0.043)
    melt_rate = random.uniform(0.004, 0.009)
    masses = []
    for snow, temperature, _, _ in forecast:
        realized_snow = max(0, random.gauss(snow, 0.09))
        realized_temperature = random.gauss(temperature, 0.65)
        increment = snow_rate * realized_snow - melt_rate * max(0, realized_temperature)
        mass = max(0, mass + increment + random.gauss(0, 0.002))
        masses.append(mass)
    return tuple(masses)


def generate_experiments(count: int, seed: int = SYNTHETIC_SEED) -> tuple[Experiment, ...]:
    """Run one independently simulated forecast and follow-up per four-day block."""
    experiments = []
    random = Random(seed)
    for index in range(count):
        as_of = SYNTHETIC_START + timedelta(days=4 * index, hours=random.randrange(24))
        mass = random.uniform(0.15, 2.2)
        temperature = random.uniform(-7, 6)
        threshold_kg = max(0.1, mass + random.uniform(-0.15, 2.25))
        readings = _readings(random, mass, temperature)
        forecast = _interval_weather(random, temperature)
        experiments.append(
            Experiment(
                id=f"simulation-{index + 1:04d}",
                as_of=as_of,
                threshold_kg=threshold_kg,
                readings=readings,
                forecast=forecast,
                observed_masses=_observed_masses(random, readings[-1][4], forecast),
            )
        )
    return tuple(experiments)


def reference_outlook(experiment: Experiment, limit_hour: int | None) -> dict:
    """Use the same weather labels and slot ordering for observed and constant-mass paths."""
    results = []
    for slot in slots_within(experiment.as_of):
        hours = experiment.forecast[slot.end_hour - SLOT_DURATION : slot.end_hour]
        before_limit = limit_hour is None or slot.end_hour < limit_hour
        score = weather_target(*weather_conditions(hours)) if before_limit else 0.0
        results.append(slot_result(slot, hours, score, before_limit))
    return select_outlook(
        results,
        already_reached=limit_hour == 0,
        reaches_limit=limit_hour is not None,
        score_tie=0.0,
    )
