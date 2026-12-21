#!/bin/bash
# Run the deployment tasks and both release scripts against an isolated Docker host simulation.
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
trap 'echo "Release state test failed at line $LINENO" >&2' ERR
mkdir "$work"/{bin,library,traefik,migrations}
export ANSIBLE_LOCAL_TEMP="$work/controller" ANSIBLE_REMOTE_TEMP="$work/remote"
export STATE_DIR="$work"
repository=ghcr.io/dcon2027-yukidaruma/yukimiru-web-sv
old="$repository@sha256:$(printf 'a%.0s' {1..64})"
new="$repository@sha256:$(printf 'b%.0s' {1..64})"
export NEW_IMAGE="$new"

# Only external programs and absolute installation paths are replaced.
for script in deploy/yukimiru-*; do
    [[ -x $script ]] || continue
    sed -e "s|/opt/yukimiru|$work|g" -e "s|/usr/local/sbin|$work/bin|g" \
        -e "s|/run/lock|$work|g" -e "s|export PATH=|export PATH=$work/bin:|" \
        "$script" > "$work/bin/${script##*/}"
done
for command in chown flock; do
    printf '#!/bin/bash\nexit 0\n' > "$work/bin/$command"
done
cat > "$work/bin/df" <<'MOCK'
#!/bin/bash
echo 'Filesystem 1024-blocks Used Available'
echo 'test 2048000 1024 2046976'
MOCK
cat > "$work/bin/docker" <<'MOCK'
#!/bin/bash
set -eu
cd "$STATE_DIR"
case "$1" in
    pull|rm) ;;
    image) echo "$NEW_IMAGE" ;;
    create) echo container ;;
    cp) touch "$3/atlas.sum" ;;
    inspect)
        if [[ $3 == *Labels* ]]; then echo previous
        elif [[ ${FAIL:-} == drift ]]; then echo 'unrelated:version healthy'
        else echo "$(cat running) ${HEALTH:-healthy}"; fi ;;
    compose)
        if [[ -n ${ANSIBLE_PHASE:-} ]]; then
            [[ $2 == --env-file && $3 == "$STATE_DIR"/.env.candidate.* ]]
            grep -Fxq "API_IMAGE=$NEW_IMAGE" "$3"
            if [[ -e original ]]; then cmp .env original; else [[ ! -e .env ]]; fi
        fi
        case " $* " in
            *" ps -q api "*) if [[ -s running ]]; then echo running-api; fi ;;
            *" exec -T mariadb "*) echo dump ;;
            *" pull api "*) [[ ${FAIL:-} != pull ]] ;;
            *" --remove-orphans "*) echo "$NEW_IMAGE" > running ;;
            *" --no-deps api "*) echo "$API_IMAGE" > running; echo "$API_IMAGE" >> attempts ;;
            *" run "*|*" up "*|*" restart "*) ;;
            *) exit 64 ;;
        esac ;;
    *) exit 64 ;;
esac
MOCK
cat > "$work/bin/curl" <<'MOCK'
#!/bin/bash
set -eu
if [[ $(cat running) == "$NEW_IMAGE" ]]; then
    [[ ${FAIL:-} != health ]]
fi
MOCK
chmod +x "$work/bin/"*

# Execute the real Ansible transaction unprivileged. The URI module simulates Traefik.
cp -R ansible/templates "$work/"
sed -e '/owner: root/d' -e '/group: root/d' -e 's/ansible.builtin.uri:/mock_uri:/' \
    -e 's/retries: 12/retries: 1/; s/delay: 5/delay: 0/' -e "s|/usr/local/sbin|$work/bin|g" \
    ansible/deploy-candidate.yml > "$work/deploy-candidate.yml"
cat > "$work/library/mock_uri.py" <<'MOCK'
#!/usr/bin/python
import json, os
from pathlib import Path
state = Path(os.environ["STATE_DIR"])
assert (state / ".env").read_bytes() == (state / "original").read_bytes()
assert (state / "running").read_text().strip() == os.environ["NEW_IMAGE"]
failed = os.getenv("FAIL") == "health"
print(json.dumps({"status": 503 if failed else 200, "failed": failed}))
MOCK
cat > "$work/test.yml" <<'PLAY'
- hosts: localhost
  gather_facts: false
  connection: local
  vars:
    ansible_python_interpreter: "{{ ansible_playbook_python }}"
    deploy_directory: "{{ playbook_dir }}"
    public_mode: private
    api_image: "{{ lookup('env', 'NEW_IMAGE') }}"
    api_version: candidate
    api_local_build: false
    r2_migrate_readings: false
    db_password: candidate-test-password
    db_root_password: root-test-password
    redis_password: redis-test-password
    ingest_token: example-ingest-token-for-test-only
  tasks:
    - ansible.builtin.import_tasks: deploy-candidate.yml
PLAY
run_ansible() {
    local result=0
    ANSIBLE_PHASE=yes FAIL="$2" PATH="$work/bin:$PATH" \
        ansible-playbook -i localhost, "$work/test.yml" -e "operation=$1" > "$work/log" || result=$?
    if [[ $result != "$3" ]]; then cat "$work/log"; exit 1; fi
    if compgen -G "$work/.env.candidate.*" >/dev/null; then exit 1; fi
    if [[ -f $work/original && ( $1 != deploy || $result != 0 ) ]]; then
        cmp "$work/.env" "$work/original"
    fi
}
run_ansible plan '' 0
[[ ! -e $work/.env ]]
printf 'API_IMAGE=%s\nAPI_VERSION=previous\nDB_PASSWORD=old-test-password\n' "$old" > "$work/original"
cp "$work/original" "$work/.env"
run_ansible plan '' 0
run_ansible apply '' 0
run_ansible deploy pull 2
run_ansible deploy health 2
run_ansible deploy drift 2
run_ansible deploy '' 0
grep -Fxq "API_IMAGE=$new" "$work/.env"
grep -Fxq 'API_VERSION=candidate' "$work/.env"
grep -Fxq 'DB_PASSWORD=candidate-test-password' "$work/.env"

# Recreate a legacy plan that recorded B while A was still serving.
echo "$old" > "$work/running"
poll="$work/bin/yukimiru-poll-release"
if FAIL=health "$poll"; then exit 1; fi
[[ $(cat "$work/attempts") == "$(printf '%s\n%s' "$new" "$old")" ]]
grep -Fxq "API_IMAGE=$old" "$work/.env"
grep -Fxq 'API_VERSION=previous' "$work/.env"
"$poll"
grep -Fxq "API_IMAGE=$new" "$work/.env"
grep -Fxq "API_VERSION=${new##*@}" "$work/.env"
: > "$work/attempts"
"$poll"
[[ ! -s $work/attempts ]]
HEALTH=unhealthy "$poll"
[[ $(cat "$work/attempts") == "$new" ]]

: > "$work/running"
: > "$work/attempts"
"$poll"
[[ $(cat "$work/attempts") == "$new" ]]
