#!/usr/bin/python3 -I
"""Send the result of the hourly check to the local Compose DogStatsD agent."""

import ipaddress
import os
import socket
import subprocess

container = subprocess.check_output(
    ["docker", "compose", "-f", "/opt/yukimiru/compose.yaml", "ps", "-q", "datadog"],
    text=True,
).strip()
address = subprocess.check_output(
    [
        "docker",
        "inspect",
        "--format",
        "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
        container,
    ],
    text=True,
).strip()
if not ipaddress.IPv4Address(address).is_private:
    raise ValueError("unexpected agent address")
success = int(os.environ.get("SERVICE_RESULT") == "success")
with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as client:
    client.sendto(
        f"yukimiru.backup.r2.health:{success}|g|#env:production,service:yukimiru-backup".encode(),
        (address, 8125),
    )
