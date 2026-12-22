#!/bin/bash
set -euo pipefail
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
trap 'echo "Release retry test failed at line $LINENO" >&2' ERR
bin=$work/bin
mkdir "$bin" "$work/migrations"
for script in yukimiru-release yukimiru-poll-release yukimiru-backup-mariadb; do
    sed -e "s|^export PATH=.*|export PATH=\"$bin:/usr/bin:/bin\"|" \
        -e "s|/usr/local/sbin|$bin|g" -e "s|/opt/yukimiru|$work|g" \
        -e "s|/run/lock|$work|g" "deploy/$script" > "$bin/$script"
done
cat > "$bin/docker" <<'EOF'
#!/bin/bash
set -euo pipefail
case ${0##*/} in
    df)
        echo "Filesystem 1024-blocks Used Available Capacity Mounted"
        echo "volume 2000000 0 ${FREE_KIB:-2000000} 0% /"
        exit 0 ;;
    wall) echo "$*" >> notifications; exit 0 ;;
    curl) [[ ${HEALTH:-fail} == ok ]]; exit ;;
    flock) [[ ${LOCK:-free} == free ]]; exit ;;
    chown) exit 0 ;;
esac
case "$*" in
    "image inspect "*) echo "$repository@$candidate" ;;
    "create "*) echo container ;;
    "cp "*) touch "$3/atlas.sum" ;;
    "compose "*" ps "*) echo api ;;
    "inspect "*) echo "$(sed -n 's/^API_IMAGE=//p' .env) healthy" ;;
    *"mariadb-dump"*)
        echo dump >> events
        case ${DUMP:-ok} in
            ok) echo "dump of $candidate" ;;
            empty) ;;
            partial) echo incomplete; exit 1 ;;
            large) printf '%2048s' oversized ;;
        esac ;;
    *"migrate apply --dry-run"*) ;;
    *"migrate apply "*) echo apply >> events ;;
    *"up -d --wait --no-deps api") echo "$API_IMAGE" >> events ;;
    "pull "*|"rm "*|*"migrate validate "*|*"up -d --wait mariadb") ;;
    *) echo "Unexpected docker command" >&2; exit 1 ;;
esac
EOF
cat > "$bin/yukimiru-api-slot" <<'MOCK'
#!/bin/bash
set -euo pipefail
case "$1" in
    matches) [[ $(sed -n 's/^API_IMAGE=//p' .env) == "$2" && ${HEALTH:-fail} == ok ]] ;;
    deploy)
        sed -n 's/^API_IMAGE=//p' "$2" >> events
        [[ ${HEALTH:-fail} == ok ]] || exit 1
        mv "$2" .env
        ;;
    *) exit 64 ;;
esac
MOCK
chmod +x "$bin"/*
for stub in df wall curl flock chown; do
    ln -s docker "$bin/$stub"
done

cd "$work"
export repository=ghcr.io/dcon2027-yukidaruma/yukimiru-web-sv
old=sha256:$(printf 'a%.0s' {1..64})
candidate=sha256:$(printf 'b%.0s' {1..64})
export candidate
printf 'DB_PASSWORD=test-password-1234\nAPI_IMAGE=%s@%s\nAPI_VERSION=%s\n' "$repository" "$old" "$old" > .env
poll=$bin/yukimiru-poll-release
release=$bin/yukimiru-release
expect_failure() {
    if "$@" > log 2>&1; then
        cat log >&2
        echo "Expected failure from $*" >&2
        exit 1
    fi
}

# A busy lock does not consume a retry. Invalid state must not bypass the limit.
expect_failure env LOCK=busy "$poll"
[[ ! -e .release-attempts ]]
printf '%s invalid\n' "$candidate" > .release-attempts
expect_failure "$poll"
grep -Fq 'Invalid automatic release state' log
[[ ! -e events ]]
printf '%s 3\n' "$old" > .release-attempts

# Health failures must roll back each time.
for attempt in 1 2 3; do
    expect_failure "$poll"
    grep -Fq "failed ($attempt/3)" log
    [[ $(cat .release-attempts) == "$candidate $attempt" ]]
    printf 'dump\napply\n%s@%s\n' "$repository" "$candidate" >> expected
    cmp events expected
done
for _ in {1..8}; do
    expect_failure env HEALTH=ok "$poll"
    grep -Fq 'paused' log
done
cmp events expected
[[ $(wc -l < notifications) -eq 1 ]]
grep -Fq "$candidate" notifications
[[ $(find backups -type f -name '*.sql' | wc -l) -eq 3 ]]
grep -Fxq "API_IMAGE=$repository@$old" .env

# An explicit deploy can recover the blocked digest. A plan cannot unblock it.
"$release" plan "$candidate"
expect_failure env FREE_KIB=1 "$release" deploy "$candidate"
[[ $(cat .release-attempts) == "$candidate 3" ]]
expect_failure "$poll"
cmp events expected
HEALTH=ok "$release" deploy "$candidate"
[[ ! -e .release-attempts ]]
grep -Fxq "API_IMAGE=$repository@$candidate" .env
[[ $(find backups -type f -name '*.sql' | wc -l) -eq 4 ]]

# Do not publish partial dumps or apply a migration when storage is insufficient.
cp events expected
expect_failure env FREE_KIB=1048576 "$release" apply "$candidate"
expect_failure env FREE_KIB=invalid "$release" apply "$candidate"
cmp events expected
for result in partial empty large; do
    expect_failure env DUMP="$result" FREE_KIB=1048577 "$release" apply "$candidate"
    echo dump >> expected
done
cmp events expected
[[ $(find backups -type f | wc -l) -eq 4 ]]
for backup in backups/*.sql; do
    grep -Fxq "dump of $candidate" "$backup"
done

# A new candidate gets its own attempt budget, even after a storage failure.
candidate=sha256:$(printf 'c%.0s' {1..64})
for _ in 1 2 3; do
    expect_failure env FREE_KIB=1 "$poll"
done
expect_failure env HEALTH=ok "$poll"
cmp events expected
candidate=sha256:$(printf 'd%.0s' {1..64})
HEALTH=ok "$poll"
[[ ! -e .release-attempts ]]
grep -Fxq "API_IMAGE=$repository@$candidate" .env
[[ $(find backups -type f -name '*.sql' | wc -l) -eq 5 ]]
