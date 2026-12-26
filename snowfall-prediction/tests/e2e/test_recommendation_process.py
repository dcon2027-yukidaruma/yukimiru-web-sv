import http.client
import json
import re
import subprocess
import sys
import time

import pytest
from recommendation_support import assert_demo_cases, assert_routes, assert_unavailable_cases


@pytest.fixture(scope="module")
def client(tmp_path_factory):
    log_path = tmp_path_factory.mktemp("recommendation-process") / "service.log"
    with log_path.open("wb") as log:
        process = subprocess.Popen(
            [sys.executable, "-m", "snowfall_prediction", "--port", "0"],
            stdout=log,
            stderr=subprocess.STDOUT,
        )
    try:
        deadline = time.monotonic() + 10
        port = None
        while time.monotonic() < deadline and process.poll() is None:
            if match := re.search(
                r"Serving on http://127\.0\.0\.1:(\d+)", log_path.read_text()
            ):
                port = int(match[1])
                break
            time.sleep(0.025)
        if port is None:
            pytest.fail(log_path.read_text())

        def send(method, path, raw=b"", content_type=""):
            connection = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
            try:
                connection.request(method, path, raw, {"Content-Type": content_type})
                response = connection.getresponse()
                headers = {name.lower(): value for name, value in response.getheaders()}
                body = response.read()
            finally:
                connection.close()
            if headers["content-type"] == "application/json":
                assert len(body) == int(headers["content-length"])
                body = json.loads(body)
            return response.status, headers, body

        yield send
    finally:
        if process.poll() is None:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)


def test_http_routes_and_model(client):
    assert_routes(client)
    assert_demo_cases(client)
    assert_unavailable_cases(client)


def test_http_rejects_oversize_body(client):
    status, _, _ = client("POST", "/v1/demo", b" " * (64 * 1024), "application/json")
    assert status == 413
