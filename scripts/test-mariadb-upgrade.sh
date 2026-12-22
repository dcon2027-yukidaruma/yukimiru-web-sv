#!/bin/bash
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
project="yukimiru-upgrade-test-$$"
export COMPOSE_PROJECT_NAME="$project"
restore_volume="${project}-restore"
restore_container="${project}-restore"
cleanup() {
    docker compose --project-directory "$work" -f "$work/compose.yaml" down -v >/dev/null 2>&1 || true
    docker rm -f "$restore_container" >/dev/null 2>&1 || true
    docker volume rm "$restore_volume" >/dev/null 2>&1 || true
    rm -rf -- "$work"
}
trap cleanup EXIT
# Exercise the actual local service definition, keeping all other services out
# of the disposable project. The old service models an existing 11.4 volume.
docker compose -f "$root/compose.yaml" config --format json | python3 -c '
import copy, json, pathlib, sys
config = json.load(sys.stdin)
service = config["services"]["mariadb"]
assert service["image"] == "mariadb:13.1"
assert service["environment"]["MARIADB_AUTO_UPGRADE"] == "1"
config["services"] = {"mariadb": service}
config["volumes"] = {"mariadb": config["volumes"]["mariadb"]}
old = copy.deepcopy(config)
old["services"]["mariadb"]["image"] = "mariadb:11.4"
old["services"]["mariadb"]["environment"].pop("MARIADB_AUTO_UPGRADE")
path = pathlib.Path(sys.argv[1])
(path / "compose.yaml").write_text(json.dumps(old))
(path / "candidate.json").write_text(json.dumps(config))
' "$work"
cd "$work"
touch .env
compose=(docker compose -f compose.yaml)
"${compose[@]}" up -d --wait --wait-timeout 120 mariadb
atlas_image=${ATLAS_IMAGE:-yukimiru-atlas:ci}
url=maria://yukimiru:local-db-password@mariadb:3306/yukimiru
atlas() {
    docker run --rm --network "${project}_default" -v "$root/migrations:/migrations:ro" "$atlas_image" "$@"
}
atlas migrate validate --dir file:///migrations
atlas migrate apply --dir file:///migrations --url "$url"
"${compose[@]}" exec -T mariadb mariadb -uroot -plocal-root-password -e '
  CREATE TABLE yukimiru.upgrade_probe (id INT PRIMARY KEY, val VARCHAR(30));
  INSERT INTO yukimiru.upgrade_probe VALUES (1,"existing-data");'
if plan_output=$("$root/deploy/yukimiru-prepare-mariadb-upgrade" mariadb:13.1 plan 2>&1); then
    echo "A plan must not replace the running database engine." >&2
    exit 1
fi
printf '%s\n' "$plan_output" | grep -F 'MariaDB image changes require a deployment maintenance window.'
"${compose[@]}" exec -T mariadb healthcheck.sh --connect --innodb_initialized
"$root/deploy/yukimiru-prepare-mariadb-upgrade" mariadb:13.1 deploy
shopt -s nullglob
archives=(backups/*.tar.gz)
[[ ${#archives[@]} == 1 ]]
sha256sum -c "${archives[0]}.sha256"
container=$("${compose[@]}" ps --all --quiet mariadb)
[[ $(docker inspect --format '{{.State.Running}}' "$container") == false ]]
cp candidate.json compose.yaml
"${compose[@]}" up -d --wait --wait-timeout 300 mariadb
"${compose[@]}" exec -T mariadb cat /var/lib/mysql/mariadb_upgrade_info | grep '^13\.1\.'
"${compose[@]}" exec -T mariadb mariadb -uroot -plocal-root-password -Nse 'SELECT val FROM yukimiru.upgrade_probe WHERE id=1' | grep -Fx existing-data
atlas migrate apply --dry-run --dir file:///migrations --url "$url"
atlas migrate apply --dir file:///migrations --url "$url"
# Verify the complete pre-upgrade backup can be restored into a separate volume
# using the source image. This never overwrites either tested database.
source=$(sed -n '2p' "${archives[0]}.source")
docker volume create "$restore_volume" >/dev/null
docker run --rm --network none --user 0:0 --mount "type=volume,source=$restore_volume,target=/data" \
    -v "$work:/backup:ro" --entrypoint tar "$source" -C /data -xzf "/backup/${archives[0]}"
docker run -d --name "$restore_container" --network none -e MARIADB_ROOT_PASSWORD=local-root-password \
    --mount "type=volume,source=$restore_volume,target=/var/lib/mysql" "$source" >/dev/null
for _ in $(seq 1 60); do
    if docker exec "$restore_container" healthcheck.sh --connect --innodb_initialized >/dev/null 2>&1; then
        break
    fi
    sleep 2
done
docker exec "$restore_container" mariadb -uroot -plocal-root-password -Nse 'SELECT VERSION()' | grep '^11\.4\.'
docker exec "$restore_container" mariadb -uroot -plocal-root-password -Nse 'SELECT val FROM yukimiru.upgrade_probe WHERE id=1' | grep -Fx existing-data
echo 'MariaDB 11.4 to 13.1 upgrade and original-version restore verified.'
