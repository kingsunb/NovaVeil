#!/usr/bin/env bash
set -euo pipefail

if [ "$#" -lt 2 ] || [ "$#" -gt 3 ]; then
    echo "usage: $0 TAG COMMIT [--require-existing]" >&2
    exit 2
fi

tag="$1"
revision="$2"
require_existing="${3:-}"
if [ -n "${require_existing}" ] && [ "${require_existing}" != "--require-existing" ]; then
    echo "unknown option: ${require_existing}" >&2
    exit 2
fi

git check-ref-format "refs/tags/${tag}"
expected="$(git rev-parse --verify "${revision}^{commit}")"
remote_refs="$(git ls-remote --tags origin "refs/tags/${tag}" "refs/tags/${tag}^{}")"
if [ -z "${remote_refs}" ]; then
    if [ "${require_existing}" = "--require-existing" ]; then
        echo "release tag is missing: ${tag}" >&2
        exit 1
    fi
    echo "new release tag: ${tag} at ${expected}"
    exit 0
fi

tag_object=""
tag_commit=""
while IFS=$'\t' read -r object ref; do
    if [ "${ref}" = "refs/tags/${tag}^{}" ]; then
        tag_commit="${object}"
    elif [ "${ref}" = "refs/tags/${tag}" ]; then
        tag_object="${object}"
    fi
done <<<"${remote_refs}"
actual="${tag_commit:-${tag_object}}"
if [ "${actual}" != "${expected}" ]; then
    echo "release tag ${tag} points to ${actual}, expected ${expected}" >&2
    exit 1
fi
echo "verified release tag: ${tag} at ${expected}"
