from datetime import datetime, timedelta, timezone

JST = timezone(timedelta(hours=9))

# Synthetic example from op#61. No live readings or weather are substituted.
DEMO_READINGS = (
    (88.59, -3.02, -4.65, 78.9, 0.814),
    (88.56, -3.09, -4.30, 87.9, 0.815),
    (88.26, -2.97, -4.60, 70.0, 0.816),
    (88.59, -3.35, -4.42, 88.0, 0.817),
    (88.56, -3.20, -4.60, 85.7, 0.818),
    (88.52, -3.00, -4.35, 83.4, 0.819),
    (88.59, -3.22, -4.22, 78.2, 0.820),
    (88.18, -3.12, -4.56, 75.1, 0.821),
    (88.36, -3.28, -4.67, 76.0, 0.822),
    (88.55, -3.21, -4.52, 69.8, 0.823),
)


def demo_payload(device_id: str, as_of: datetime, threshold_kg: float) -> dict:
    as_of = as_of.astimezone(JST)
    readings = []
    for index, reading in enumerate(DEMO_READINGS):
        distance, probe_temp, air_temp, humidity, mass = reading
        readings.append(
            {
                "observed_at": (as_of - timedelta(seconds=90 * (9 - index))).isoformat(),
                "distance_cm": distance,
                "probe_temperature_c": probe_temp,
                "air_temperature_c": air_temp,
                "humidity_percent": humidity,
                "snow_mass_kg": mass,
            }
        )
    hours = []
    for hour in range(1, 73):
        snowfall, gust, precipitation = 0.5, 7, 80
        if 27 <= hour <= 30:
            snowfall, gust, precipitation = 0, 3, 20
        if 51 <= hour <= 54:
            snowfall, gust, precipitation = 0, 2, 10
        hours.append(
            {
                "ends_at": (as_of + timedelta(hours=hour)).isoformat(),
                "snowfall_cm": snowfall,
                "temperature_c": -1.5,
                "wind_gust_mps": gust,
                "precipitation_probability_percent": precipitation,
            }
        )
    return {
        "source": "simulation",
        "device_id": device_id,
        "experiment_id": "op-61-v0.4-demo",
        "as_of": as_of.isoformat(),
        "threshold_kg": threshold_kg,
        "mass_calibrated": True,
        "readings": readings,
        "forecast": {
            "fetched_at": (as_of - timedelta(minutes=15)).isoformat(),
            "hours": hours,
        },
    }
