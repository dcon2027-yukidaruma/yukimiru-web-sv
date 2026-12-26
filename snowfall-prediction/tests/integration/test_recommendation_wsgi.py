import io
import json
from wsgiref.util import setup_testing_defaults
from wsgiref.validate import validator

from recommendation_support import assert_demo_cases, assert_routes, assert_unavailable_cases

from snowfall_prediction.model import load_model
from snowfall_prediction.server import Application


def test_wsgi_routes_and_model():
    app = validator(Application(load_model()))

    def client(method, path, raw=b"", content_type=""):
        environ = {
            "SCRIPT_NAME": "",
            "PATH_INFO": path,
            "REQUEST_METHOD": method,
            "QUERY_STRING": "",
            "CONTENT_TYPE": content_type,
            "CONTENT_LENGTH": str(len(raw)) if raw else "",
            "wsgi.input": io.BytesIO(raw),
        }
        setup_testing_defaults(environ)
        response = {}

        def start_response(status, headers, _exc_info=None):
            response.update(status=int(status.split()[0]), headers=dict(headers))

        iterator = app(environ, start_response)
        try:
            body = b"".join(iterator)
        finally:
            iterator.close()
        assert len(body) == int(response["headers"]["Content-Length"])
        assert response["headers"]["Content-Type"] == "application/json"
        headers = {key.lower(): value for key, value in response["headers"].items()}
        return response["status"], headers, json.loads(body)

    assert_routes(client)
    assert_demo_cases(client)
    assert_unavailable_cases(client)
