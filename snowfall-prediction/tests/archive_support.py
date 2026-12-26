"""Synthetic weather and field logs shared by the archival test suites."""

import json
from contextlib import contextmanager
from datetime import UTC, datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread

ANCHOR = datetime(2026, 12, 21, 21, tzinfo=UTC)  # 06:00 JST


def weather(anchor=ANCHOR, *, fetched_at=None, snowfall=0.5):
    hours = [
        {
            "time": (anchor + timedelta(hours=hour)).isoformat(),
            "snowfall_cm": snowfall,
            "temperature_c": -1.5,
            "wind_gust_m_s": 7,
            "precipitation_probability_percent": 80,
        }
        for hour in range(1, 73)
    ]
    return {
        "status": "fresh",
        "fetched_at": (fetched_at or anchor - timedelta(minutes=19)).isoformat(),
        "provider": "Open-Meteo",
        "source_url": "https://open-meteo.com/",
        "location": "新潟県長岡市周辺",
        "hours": hours[:24],
        "later_hours": hours[24:],
    }


def experiment(anchor=ANCHOR, *, label_offset=0):
    # The future row at each hour is intentionally sparse. Pairing may use it as
    # a label, but never as a feature or as a substitute for a missing reading.
    times = [anchor - timedelta(seconds=index * 90) for index in reversed(range(10))]
    times += [anchor + timedelta(hours=hour, seconds=label_offset) for hour in range(1, 73)]
    observations = [
        {
            "observed_at": at.isoformat(),
            "available_at": at.isoformat(),
            "distance_cm": 88.6,
            "probe_temperature_c": -3.2,
            "air_temperature_c": -4.5,
            "humidity_percent": 78.9,
            "snow_mass_kg": 0.82 + index / 100,
            "mass_calibrated": True,
        }
        for index, at in enumerate(times)
    ]
    return {
        "experiment_id": "plate-trial-01",
        "device_id": "roof-01",
        "source": "measured",
        "calibration_id": "plate-calibration-01",
        "starts_at": (anchor - timedelta(minutes=20)).isoformat(),
        "ends_at": (anchor + timedelta(hours=72, minutes=1)).isoformat(),
        "interventions": [],
        "observations": observations,
    }


@contextmanager
def weather_endpoint(body):
    encoded = body if isinstance(body, bytes) else json.dumps(body).encode()

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            if (
                self.path != "/api/v1/weather"
                or self.headers.get("Accept") != "application/json"
            ):
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(encoded)))
            self.end_headers()
            self.wfile.write(encoded)

        def log_request(self, code="-", size="-"):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = Thread(
            target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True
        )
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}/api/v1/weather"
        finally:
            server.shutdown()
            thread.join()
