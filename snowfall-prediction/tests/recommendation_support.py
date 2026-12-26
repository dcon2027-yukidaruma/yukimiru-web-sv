import json
from datetime import datetime, timedelta

from snowfall_prediction.demo import demo_payload

AS_OF = datetime.fromisoformat("2025-11-29T06:00:00+09:00")
DEVICE = "demo-plate"
DEMO_REQUEST = {"device_id": DEVICE, "as_of": AS_OF.isoformat(), "threshold_kg": 1.35}


def input_payload(threshold=1.35):
    return demo_payload(DEVICE, AS_OF, threshold)


def simulate_fault(payload, fault):
    match fault:
        case "missing_mass":
            payload["readings"][-1]["snow_mass_kg"] = None
        case "uncalibrated":
            payload["mass_calibrated"] = False
        case "missing_history":
            payload["readings"] = []
        case "short_history":
            payload["readings"].pop(0)
        case "bad_reading":
            payload["readings"][0] = None
        case "missing_experiment":
            del payload["experiment_id"]
        case "mixed_experiment":
            payload["readings"][0]["experiment_id"] = "different-plate"
        case "mixed_device_latest":
            payload["readings"][-1]["device_id"] = "different-device"
        case "future_reading":
            payload["readings"][-1]["observed_at"] = (
                AS_OF + timedelta(seconds=1)
            ).isoformat()
        case "irregular_reading":
            payload["readings"][0]["observed_at"] = payload["readings"][1]["observed_at"]
        case "stale_readings":
            for reading in payload["readings"]:
                observed = datetime.fromisoformat(reading["observed_at"])
                reading["observed_at"] = (observed - timedelta(seconds=113)).isoformat()
        case "missing_forecast":
            del payload["forecast"]
        case "short_forecast":
            payload["forecast"]["hours"].pop()
        case "invalid_forecast_hour":
            payload["forecast"]["hours"][0] = None
        case "wrong_forecast_boundary":
            payload["forecast"]["hours"][0]["ends_at"] = AS_OF.isoformat()
        case "missing_forecast_gust":
            del payload["forecast"]["hours"][0]["wind_gust_mps"]
        case "future_forecast":
            payload["forecast"]["fetched_at"] = (AS_OF + timedelta(minutes=1)).isoformat()
        case "stale_forecast":
            payload["forecast"]["fetched_at"] = (AS_OF - timedelta(hours=7)).isoformat()
        case _:
            raise AssertionError(fault)
    return payload


SIMULATION_FAULTS = [
    ("missing_mass", "missing_or_invalid_reading"),
    ("uncalibrated", "uncalibrated_mass"),
    ("missing_history", "missing_or_invalid_reading"),
    ("short_history", "missing_or_invalid_reading"),
    ("bad_reading", "missing_or_invalid_reading"),
    ("missing_experiment", "missing_or_invalid_reading"),
    ("mixed_experiment", "missing_or_invalid_reading"),
    ("mixed_device_latest", "missing_or_invalid_reading"),
    ("future_reading", "missing_or_invalid_reading"),
    ("irregular_reading", "invalid_reading_interval"),
    ("stale_readings", "stale_readings"),
    ("missing_forecast", "missing_or_invalid_forecast"),
    ("short_forecast", "missing_or_invalid_forecast"),
    ("invalid_forecast_hour", "missing_or_invalid_forecast"),
    ("wrong_forecast_boundary", "missing_or_invalid_forecast"),
    ("missing_forecast_gust", "missing_or_invalid_forecast"),
    ("future_forecast", "future_forecast"),
    ("stale_forecast", "stale_forecast"),
]


def measured_payload(calibrated):
    return {
        **DEMO_REQUEST,
        "source": "measured",
        "mass_calibrated": calibrated,
        "readings": [
            {
                "observed_at": (AS_OF + timedelta(minutes=30)).isoformat(),
                "distance_cm": 97.4,
                "snow_mass_kg": 0.5,
            }
        ],
    }


def post(client, path, payload):
    return client("POST", path, json.dumps(payload).encode(), "application/json")


def assert_routes(client):
    status, headers, body = client("GET", "/healthz")
    assert status == 200
    assert headers["cache-control"] == "no-store"
    assert body["status"] == "ok"
    assert body["model_version"].startswith("snow-removal-v1-")
    status, headers, _ = client("POST", "/healthz")
    assert status == 405
    assert headers["allow"] == "GET"
    status, headers, _ = client("GET", "/v1/demo")
    assert status == 405
    assert headers["allow"] == "POST"
    assert client("GET", "/absent")[0] == 404

    status, _, body = client("POST", "/v1/demo", b"{}", "text/plain")
    assert (status, body) == (415, {"error": "expected_json"})
    for payload, error in (
        (b"", "invalid_body_size"),
        (b"{", "invalid_json"),
        (b"[]", "invalid_json"),
        (b"\xff", "invalid_json"),
    ):
        status, _, body = client("POST", "/v1/demo", payload, "application/json")
        assert (status, body) == (400, {"error": error})
    for override, error in (
        ({"device_id": ""}, "invalid_device_id"),
        ({"as_of": "2025-11-31T03:00:00Z"}, "invalid_as_of"),
        ({"as_of": "2025-11-29T03:01:00+09:00"}, "invalid_as_of"),
        ({"as_of": "9999-12-31T23:00:00-09:00"}, "invalid_as_of"),
        ({"threshold_kg": True}, "invalid_threshold_kg"),
        ({"threshold_kg": 20}, "invalid_threshold_kg"),
        ({"source": "unknown"}, "invalid_source"),
    ):
        status, _, body = post(client, "/v1/recommendation", DEMO_REQUEST | override)
        assert (status, body) == (400, {"error": error})


def assert_demo_cases(client):
    status, _, body = post(client, "/v1/demo", DEMO_REQUEST)
    assert status == 200
    assert body["status"] == "candidate"
    assert body["source"] == body["model_source"] == "simulation"
    assert body["uncertainty"] == "unvalidated_on_real_snow"
    assert body["device_id"] == DEVICE
    assert body["latest"]["snow_mass_kg"] == 0.823
    assert body["candidate"]["start"] == "2025-11-30T08:00:00+09:00"
    assert body["candidate"]["end"] == "2025-11-30T12:00:00+09:00"
    assert body["candidate"] in body["slots"]
    assert len(body["slots"]) == 6
    assert all(0 <= slot["score"] <= 1 for slot in body["slots"])
    assert body["weather_reference"] is None

    status, _, body = post(client, "/v1/demo", DEMO_REQUEST | {"threshold_kg": 4})
    assert status == 200
    assert body["status"] == "not_reached"
    assert body["candidate"] is None
    assert body["weather_reference"]["start"] == "2025-12-01T08:00:00+09:00"
    assert body["weather_reference"]["end"] == "2025-12-01T12:00:00+09:00"
    for threshold, expected in ((0.1, "already_reached"), (0.85, "no_slot")):
        status, _, body = post(client, "/v1/demo", DEMO_REQUEST | {"threshold_kg": threshold})
        assert status == 200
        assert body["status"] == expected
        assert body["candidate"] is None
        assert body["weather_reference"] is None


def assert_unavailable_cases(client):
    for fault, reason in SIMULATION_FAULTS:
        status, _, body = post(
            client, "/v1/recommendation", simulate_fault(input_payload(), fault)
        )
        assert status == 200, fault
        assert body["status"] == "unavailable", fault
        assert body["reason"] == reason, fault
        assert body["candidate"] is None
        assert body["weather_reference"] is None
        assert body["slots"] == []
        if fault in ("missing_mass", "uncalibrated"):
            assert body["latest"]["distance_cm"] == 88.55
            assert body["latest"]["snow_mass_kg"] is None
        if fault == "mixed_device_latest":
            assert body["latest"]["observed_at"] == "2025-11-29T05:58:30+09:00"

    for calibrated, reason in (
        (False, "uncalibrated_mass"),
        (True, "unvalidated_on_real_snow"),
    ):
        status, _, body = post(client, "/v1/recommendation", measured_payload(calibrated))
        assert status == 200
        assert body["source"] == "measured"
        assert body["model_source"] == "simulation"
        assert body["status"] == "unavailable"
        assert body["reason"] == reason
        assert body["latest"]["observed_at"] == "2025-11-29T06:30:00+09:00"
        assert body["latest"]["distance_cm"] == 97.4
