import argparse
import json
import logging
from http import HTTPStatus

from waitress import serve

from .model import Model, load_model
from .recommendation import InvalidRequest, demo, recommendation

MAX_BODY_BYTES = 32 * 1024


class Application:
    def __init__(self, model: Model):
        self.model = model

    def __call__(self, environ, start_response):
        path = environ["PATH_INFO"]
        method = environ["REQUEST_METHOD"]
        if path == "/healthz":
            if method != "GET":
                return respond(
                    start_response,
                    HTTPStatus.METHOD_NOT_ALLOWED,
                    {"error": "method_not_allowed"},
                    allow="GET",
                )
            return respond(
                start_response,
                HTTPStatus.OK,
                {"status": "ok", "model_version": self.model.version},
            )
        if path not in ("/v1/recommendation", "/v1/demo"):
            return respond(start_response, HTTPStatus.NOT_FOUND, {"error": "not_found"})
        if method != "POST":
            return respond(
                start_response,
                HTTPStatus.METHOD_NOT_ALLOWED,
                {"error": "method_not_allowed"},
                allow="POST",
            )
        content_type = environ.get("CONTENT_TYPE", "").partition(";")[0].strip().lower()
        if content_type != "application/json":
            return respond(
                start_response, HTTPStatus.UNSUPPORTED_MEDIA_TYPE, {"error": "expected_json"}
            )
        try:
            content_length = int(environ.get("CONTENT_LENGTH", ""))
        except ValueError:
            content_length = 0
        if not 0 < content_length <= MAX_BODY_BYTES:
            return respond(
                start_response, HTTPStatus.BAD_REQUEST, {"error": "invalid_body_size"}
            )
        try:
            payload = json.loads(environ["wsgi.input"].read(content_length).decode("utf-8"))
        except (ValueError, RecursionError):
            return respond(start_response, HTTPStatus.BAD_REQUEST, {"error": "invalid_json"})
        if not isinstance(payload, dict):
            return respond(start_response, HTTPStatus.BAD_REQUEST, {"error": "invalid_json"})
        try:
            action = recommendation if path == "/v1/recommendation" else demo
            result = action(self.model, payload)
        except InvalidRequest as exc:
            return respond(start_response, HTTPStatus.BAD_REQUEST, {"error": str(exc)})
        return respond(start_response, HTTPStatus.OK, result)


def respond(start_response, status: HTTPStatus, result: dict, *, allow: str | None = None):
    body = json.dumps(result, allow_nan=False, separators=(",", ":")).encode("utf-8")
    headers = [
        ("Content-Type", "application/json"),
        ("Content-Length", str(len(body))),
        ("Cache-Control", "no-store"),
    ]
    if allow is not None:
        headers.append(("Allow", allow))
    start_response(f"{status.value} {status.phrase}", headers)
    return [body]


def main():
    parser = argparse.ArgumentParser(
        description="Yukimiru snow removal recommendation service"
    )
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", default=8080, type=int)
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO)
    serve(
        Application(load_model()),
        host=args.host,
        port=args.port,
        threads=4,
        connection_limit=32,
        channel_timeout=15,
        max_request_header_size=16 * 1024,
        max_request_body_size=MAX_BODY_BYTES,
    )
