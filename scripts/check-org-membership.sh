#!/bin/bash
set -euo pipefail
# Installation GITHUB_TOKEN does not have organization member permissions.
# A dedicated fine-grained token with Members: read is required.
if [[ -z ${GH_TOKEN:-} ]]; then
    echo "ATLAS_MEMBERS_TOKEN is required." >&2
    exit 1
fi
if [[ $# == 0 ]]; then
    exit 64
fi
for actor in "$@"; do
    [[ $actor =~ ^[A-Za-z0-9][A-Za-z0-9-]{0,38}$ ]] || exit 64
    # The API returns 204 only for organization members. Fail closed on any error.
    if ! gh api --silent "orgs/dcon2027-yukidaruma/members/$actor"; then
        echo "Organization membership could not be confirmed for $actor." >&2
        exit 1
    fi
done
