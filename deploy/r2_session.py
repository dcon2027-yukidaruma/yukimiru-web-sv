#!/usr/bin/python3 -I
"""Mint a short-lived R2 reader for one backup. Never pass the API environment on."""

import base64
import hashlib
import json
import os
import pwd
import re
import tempfile
import time
from pathlib import Path
from urllib.parse import urlparse


def credentials(env, now):
    # https://developers.cloudflare.com/r2/api/s3/temporary-credentials/
    import jwt

    endpoint = env["R2_ENDPOINT"]
    if not re.fullmatch(
        r"https://[a-f0-9]{32}(?:\.[a-z]+)?\.r2\.cloudflarestorage\.com", endpoint
    ):
        raise ValueError("unexpected R2 endpoint")
    host = urlparse(endpoint).hostname
    key = env["R2_ACCESS_KEY_ID"]
    bucket = env["R2_BUCKET"]
    token = jwt.encode(
        dict(
            sub=host.split(".")[0],
            iss=key,
            aud=host,
            iat=now,
            exp=now + 3600,
            bucket=bucket,
            scope="object-read-only",
            paths={"prefixPaths": ["readings/v1/"], "objectPaths": []},
        ),
        env["R2_SECRET_ACCESS_KEY"],
        algorithm="HS256",
    )
    return dict(
        endpoint_url=endpoint,
        bucket=bucket,
        aws_access_key_id=key,
        aws_secret_access_key=hashlib.sha256(token.encode()).hexdigest(),
        aws_session_token=base64.b64encode(b"jwt/" + token.encode()).decode(),
    )


def main():
    env = {}
    for line in Path("/opt/yukimiru/.env").read_text().splitlines():
        key, _, value = line.partition("=")
        if key.startswith("R2_"):
            env[key] = value.strip().strip('"').strip("'")
    session = credentials(env, int(time.time()))
    directory = Path("/run/yukimiru-r2-snapshot")
    with tempfile.NamedTemporaryFile(mode="w", dir=directory, delete=False) as out:
        json.dump(session, out)
        out.flush()
        os.fchown(out.fileno(), pwd.getpwnam("yukimiru-r2").pw_uid, -1)
    os.replace(out.name, directory / "session")


if __name__ == "__main__":
    main()
