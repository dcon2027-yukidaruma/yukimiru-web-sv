#!/bin/bash
set -euo pipefail
cd -- "$(dirname -- "$0")"

install -d -m 0750 -o 10001 -g 10001 /var/lib/yukimiru-snowfall-archive
install -m 0755 yukimiru-snowfall /usr/local/sbin/yukimiru-snowfall
install -m 0644 yukimiru-snowfall-{release,archive}.{service,timer} /etc/systemd/system/
systemctl daemon-reload
systemctl start yukimiru-snowfall-release.service
systemctl enable --now yukimiru-snowfall-{release,archive}.timer
bash enable-api.sh
