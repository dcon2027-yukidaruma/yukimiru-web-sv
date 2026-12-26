import io
import json
import runpy
import sys
from datetime import timedelta

import pytest
from recommendation_support import (
    AS_OF,
    DEVICE,
    assert_demo_cases,
    assert_routes,
    assert_unavailable_cases,
    input_payload,
)

from snowfall_prediction import server
from snowfall_prediction.model import load_model
from snowfall_prediction.recommendation import validate_forecast, validate_readings


def test_http_dispatch():
    app = server.Application(load_model())

    def client(method, path, raw=b"", content_type=""):
        response = {}

        def start_response(status, headers):
            response.update(status=int(status.split()[0]), headers=dict(headers))

        body = app(
            {
                "PATH_INFO": path,
                "REQUEST_METHOD": method,
                "CONTENT_LENGTH": str(len(raw)) if raw else "",
                "CONTENT_TYPE": content_type,
                "wsgi.input": io.BytesIO(raw),
            },
            start_response,
        )
        headers = {key.lower(): value for key, value in response["headers"].items()}
        return response["status"], headers, json.loads(b"".join(body))

    assert_routes(client)
    assert_demo_cases(client)
    assert_unavailable_cases(client)
    assert client("POST", "/v1/demo", b" " * 32769, "application/json")[0] == 400


@pytest.mark.parametrize("interval_s", [67.5, 112.5])
def test_reading_interval_and_recency_accept_exact_boundary(interval_s):
    payload = input_payload()
    for index, reading in enumerate(payload["readings"]):
        seconds_before = 112.5 + (9 - index) * interval_s
        reading["observed_at"] = (AS_OF - timedelta(seconds=seconds_before)).isoformat()
    values, error = validate_readings(
        payload["readings"], AS_OF, DEVICE, payload["experiment_id"]
    )
    assert error is None
    assert len(values) == 10
    assert values[-1][-1] == 0.823


def test_forecast_accepts_exact_six_hour_age():
    forecast = input_payload()["forecast"]
    forecast["fetched_at"] = (AS_OF - timedelta(hours=6)).isoformat()
    values, error = validate_forecast(forecast, AS_OF)
    assert error is None
    assert len(values) == 72


def test_cli_starts_with_locally_bound_defaults(monkeypatch):
    served = {}

    def serve(app, **kwargs):
        served.update(app=app, **kwargs)

    monkeypatch.setattr(server, "serve", serve)
    monkeypatch.setattr(sys, "argv", ["snowfall-prediction"])
    runpy.run_module("snowfall_prediction", run_name="__main__")
    assert served["host"] == "127.0.0.1"
    assert served["port"] == 8080
    assert served["max_request_body_size"] == server.MAX_BODY_BYTES
    assert served["app"].model.source == "simulation"
