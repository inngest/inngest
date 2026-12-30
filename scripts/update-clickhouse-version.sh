#!/usr/bin/env bash
#
# Bumps the pinned ClickHouse release in pkg/clickhouse/driver/pinned.go to
# ClickHouse's latest stable/LTS GitHub release (or to an explicit tag passed
# as the first argument, e.g. "v26.10.4.207-stable"), re-downloading each
# platform's release archive to recompute pinnedChecksums and checking them
# against the digests published for the release. Regenerates pinned.go
# wholesale (rather than patching it in place) so the file always matches its
# own generator.

set -euo pipefail

usage() {
    echo "Usage: $(basename "$0") [release-tag]" >&2
    echo "  Example: $(basename "$0") v26.10.4.207-stable" >&2
}

if [[ $# -gt 1 ]]; then
    usage
    exit 1
fi
if [[ $# -eq 1 && ( "$1" == "-h" || "$1" == "--help" ) ]]; then
    usage
    exit 0
fi

for cmd in curl jq gofmt; do
    if ! command -v "${cmd}" >/dev/null 2>&1; then
        echo "error: required command not found: ${cmd}" >&2
        exit 1
    fi
done

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
target="${repo_root}/pkg/clickhouse/driver/pinned.go"
api="https://api.github.com/repos/ClickHouse/ClickHouse/releases"

sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print tolower($1)}'
    else
        shasum -a 256 "$1" | awk '{print tolower($1)}'
    fi
}

sha512_of() {
    if command -v sha512sum >/dev/null 2>&1; then
        sha512sum "$1" | awk '{print tolower($1)}'
    else
        shasum -a 512 "$1" | awk '{print tolower($1)}'
    fi
}

github_api_get() {
    local url="$1"
    local token="${GITHUB_TOKEN:-${GH_TOKEN:-}}"
    if [[ -n "${token}" ]]; then
        curl -sSfL \
            -H "Accept: application/vnd.github+json" \
            -H "Authorization: Bearer ${token}" \
            "${url}"
    else
        curl -sSfL \
            -H "Accept: application/vnd.github+json" \
            "${url}"
    fi
}

if [[ $# -eq 1 ]]; then
    release_url="${api}/tags/$1"
    echo "Fetching ${release_url}"
    release="$(github_api_get "${release_url}")"
else
    releases_url="${api}?per_page=30"
    echo "Fetching ${releases_url}"
    releases="$(github_api_get "${releases_url}")"
    # ClickHouse publishes maintenance patches for older stable/LTS branches
    # alongside newer branches, so /releases/latest can point to an older
    # branch. Pick the highest numeric version among non-draft, non-prerelease
    # -stable/-lts releases that already include all four required archives.
    release="$(jq '
        [
            .[]
            | select(.prerelease == false and .draft == false)
            | select(.tag_name | test("^v[0-9]+(\\.[0-9]+)+-(stable|lts)$"))
            | (.tag_name | ltrimstr("v") | split("-")[0]) as $ver
            | ([.assets[].name]) as $names
            | select(
                ($names | index("clickhouse-macos-aarch64.zip")) != null
                and ($names | index("clickhouse-macos.zip")) != null
                and ($names | index("clickhouse-common-static-" + $ver + "-amd64.tgz")) != null
                and ($names | index("clickhouse-common-static-" + $ver + "-arm64.tgz")) != null
            )
        ]
        | sort_by(.tag_name | ltrimstr("v") | split("-")[0] | split(".") | map(tonumber))
        | last
    ' <<<"${releases}")"
    if [[ -z "${release}" || "${release}" == "null" ]]; then
        echo "error: no complete stable or LTS ClickHouse release found in ${releases_url}" >&2
        exit 1
    fi
fi

version="$(jq -r '.tag_name // ""' <<<"${release}")"
if [[ -z "${version}" ]]; then
    echo "error: could not determine release tag_name from GitHub API response" >&2
    exit 1
fi
if [[ "$(jq -r .prerelease <<<"${release}")" != "false" || "$(jq -r .draft <<<"${release}")" != "false" ]]; then
    echo "error: ${version} is a prerelease or draft, pin a stable or LTS release" >&2
    exit 1
fi
if [[ ! "${version}" =~ ^v[0-9]+(\.[0-9]+)+-(stable|lts)$ ]]; then
    echo "error: ${version} does not match expected ClickHouse stable/LTS tag format (v<ver>-stable or v<ver>-lts)" >&2
    exit 1
fi

version_num="${version#v}"
version_num="${version_num%-*}"

echo "Release: ${version} (version ${version_num})"

base_url="https://github.com/ClickHouse/ClickHouse/releases/download/${version}/"
macos_arm64_asset="clickhouse-macos-aarch64.zip"
macos_amd64_asset="clickhouse-macos.zip"
linux_amd64_asset="clickhouse-common-static-${version_num}-amd64.tgz"
linux_arm64_asset="clickhouse-common-static-${version_num}-arm64.tgz"

workdir="$(mktemp -d)"
trap 'rm -rf "${workdir}"' EXIT

verified_sum=""
download_and_verify() {
    local asset="$1"
    local has_asset published sha512_asset expected_sha512 got_sha512 sum

    has_asset="$(jq -r --arg n "${asset}" '.assets[] | select(.name == $n) | .name' <<<"${release}")"
    if [[ -z "${has_asset}" ]]; then
        echo "error: ${version} has no release asset named ${asset}" >&2
        exit 1
    fi

    echo "Downloading ${asset}"
    curl -sSfL "${base_url}${asset}" -o "${workdir}/${asset}"
    sum="$(sha256_of "${workdir}/${asset}")"

    published="$(jq -r --arg n "${asset}" '.assets[] | select(.name == $n) | .digest // ""' <<<"${release}")"
    if [[ -z "${published}" ]]; then
        echo "error: ${version} has no published digest for ${asset}" >&2
        exit 1
    fi
    if [[ "${published}" != "sha256:${sum}" ]]; then
        echo "error: ${asset} hashes to sha256:${sum}, but ${version} publishes ${published}" >&2
        exit 1
    fi

    # ClickHouse also publishes .sha512 sidecars for Linux static tarballs;
    # verify against them as well whenever present.
    sha512_asset="$(jq -r --arg n "${asset}.sha512" '.assets[] | select(.name == $n) | .name' <<<"${release}")"
    if [[ -n "${sha512_asset}" ]]; then
        echo "Verifying ${sha512_asset}"
        curl -sSfL "${base_url}${sha512_asset}" -o "${workdir}/${sha512_asset}"
        expected_sha512="$(tr -d '\r' <"${workdir}/${sha512_asset}" | awk 'NR==1 {print tolower($1)}')"
        if [[ -z "${expected_sha512}" ]]; then
            echo "error: ${sha512_asset} is empty" >&2
            exit 1
        fi
        got_sha512="$(sha512_of "${workdir}/${asset}")"
        if [[ "${got_sha512}" != "${expected_sha512}" ]]; then
            echo "error: ${asset} sha512 is ${got_sha512}, but ${sha512_asset} publishes ${expected_sha512}" >&2
            exit 1
        fi
    fi

    rm -f "${workdir}/${asset}" "${workdir}/${asset}.sha512"
    verified_sum="${sum}"
}

download_and_verify "${macos_arm64_asset}"
sum_macos_arm64="${verified_sum}"

download_and_verify "${macos_amd64_asset}"
sum_macos_amd64="${verified_sum}"

download_and_verify "${linux_amd64_asset}"
sum_linux_amd64="${verified_sum}"

download_and_verify "${linux_arm64_asset}"
sum_linux_arm64="${verified_sum}"

echo "Writing ${target}"
cat >"${target}" <<EOF
// Code generated by scripts/update-clickhouse-version.sh. DO NOT EDIT.

package driver

// PinnedVersion is the ClickHouse GitHub release tag downloaded by
// EnsureBinary when no local clickhouse binary is present.
const PinnedVersion = "${version}"

// pinnedVersionNum is the numeric version segment embedded in Linux static
// tarball asset filenames.
const pinnedVersionNum = "${version_num}"

// pinnedChecksums maps release asset filenames to lowercase hex SHA-256
// digests. They were computed by downloading each archive at pin time and
// verified against the digests published for the release, so EnsureBinary
// fails closed when a digest is missing or mismatched.
var pinnedChecksums = map[string]string{
	"clickhouse-macos-aarch64.zip":                                "${sum_macos_arm64}",
	"clickhouse-macos.zip":                                        "${sum_macos_amd64}",
	"clickhouse-common-static-" + pinnedVersionNum + "-amd64.tgz": "${sum_linux_amd64}",
	"clickhouse-common-static-" + pinnedVersionNum + "-arm64.tgz": "${sum_linux_arm64}",
}
EOF

gofmt -w "${target}"

echo
echo "Pinned ClickHouse release updated to ${version}."
echo "Review the diff (and update version literals in pkg/clickhouse/driver/download_test.go if needed), then run:"
echo "  go build ./pkg/clickhouse/driver/..."
echo "  go test ./pkg/clickhouse/driver/..."
