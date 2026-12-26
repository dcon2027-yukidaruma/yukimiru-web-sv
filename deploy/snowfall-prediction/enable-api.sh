#!/bin/bash
set -euo pipefail
umask 077
cd /opt/yukimiru

# Use the same lock as the blue-green release. Do not recreate running slots.
exec 9>/run/lock/yukimiru-release.lock
flock -w 60 9 || { echo 'The API release is still in progress.' >&2; exit 75; }
candidate=$(mktemp .snowfall-compose.XXXXXXXX)
trap 'rm -f -- "$candidate"' EXIT

awk '
    /^  [a-z-]+:($| )/ {
        api = ($0 == "  api: &api")
        anchors += api
    }
    api && /^      SNOWFALL_PREDICTION_URL: / { configured++ }
    api && /^      YUKIMIRU_SERVICE_MODE: / {
        insert_at = NR
        markers++
    }
    { lines[NR] = $0 }
    END {
        if (anchors != 1 || markers != 1 || configured > 1) exit 65
        for (line = 1; line <= NR; line++) {
            print lines[line]
            if (!configured && line == insert_at) {
                print "      SNOWFALL_PREDICTION_URL: \"${SNOWFALL_PREDICTION_URL-http://snowfall-prediction:8080}\""
            }
        }
    }
' compose.yaml > "$candidate"

docker compose --env-file .env -f "$candidate" --profile green --profile realtime config --quiet
if ! cmp -s compose.yaml "$candidate"; then
    chmod --reference=compose.yaml "$candidate"
    chown --reference=compose.yaml "$candidate"
    mv -- "$candidate" compose.yaml
    echo 'Prediction endpoint will be configured on the next Go slot deployment.'
fi
