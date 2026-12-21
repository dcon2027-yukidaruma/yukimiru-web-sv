#!/bin/sh
set -eu

server_dir=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
workspace=$(dirname "$server_dir")
client_dir="$workspace/yukimiru-client"
emulator_dir="$workspace/rpi-emulator"
front_dir="$workspace/yukimiru-web-front"
api_url=${YUKIMIRU_DEMO_API_URL:-http://127.0.0.1:8080}
device_id=roof-01

upload() {
    mkdir -p "$client_dir/.demo"
    (cd "$client_dir" && uv run --locked yukimiru upload \
        --api-url "$api_url/api/v1/readings" --device-id "$device_id" \
        --simulation-file "$1" --spool "$client_dir/.demo/outbox.sqlite3")
}

seed() {
    preset=${1:-normal}
    case "$preset" in
        normal|disconnected|miswired|bad-data|empty) ;;
        *) echo "Invalid emulator preset: $preset" >&2; return 2 ;;
    esac
    scratch=$(mktemp -d)
    output="$scratch/readings.json"
    scenario="$scratch/scenario.json"
    trap 'rm -f "$output" "$scenario"; rmdir "$scratch"' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    status=0
    if [ "$preset" = empty ]; then
        printf '%s\n' '{"sensors":{}}' >"$scenario"
        (cd "$emulator_dir" && uv run --locked rpi-emulator simulate --scenario "$scenario" --json) >"$output" || status=$?
    else
        (cd "$emulator_dir" && uv run --locked rpi-emulator simulate --preset "$preset" --json) >"$output" || status=$?
    fi
    if [ "$status" -gt 1 ]; then
        return "$status"
    fi
    upload "$output"
    rm -f "$output" "$scenario"
    rmdir "$scratch"
    trap - EXIT INT TERM
}

case "${1:-up}" in
    up)
        (cd "$server_dir" && docker compose up --build --wait)
        seed normal
        cd "$front_dir"
        npm ci
        NEXT_PUBLIC_API_URL="$api_url" npm run dev
        ;;
    seed)
        seed "${2:-normal}"
        ;;
    replay)
        if [ "$#" -ne 2 ] || [ ! -f "$2" ]; then
            echo "Provide an existing emulator capture JSON file." >&2
            exit 2
        fi
        capture_dir=$(CDPATH='' cd -- "$(dirname -- "$2")" && pwd)
        upload "$capture_dir/$(basename -- "$2")"
        ;;
    dashboard)
        curl --fail --silent --show-error "$api_url/api/v1/dashboard?device_id=$device_id&source=simulation"
        ;;
    stop)
        (cd "$server_dir" && docker compose stop)
        ;;
    *)
        echo "Usage: $0 {up|seed [normal|disconnected|miswired|bad-data|empty]|replay file.json|dashboard|stop}" >&2
        exit 2
        ;;
esac
