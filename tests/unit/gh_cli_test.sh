#!/usr/bin/env bash
set -euo pipefail

# Guards the GitHub CLI install in the runner Dockerfile (docs/18 §3.8): the
# .deb must stay version-pinned, checksum-pinned per architecture, verified
# right after download, and installed from the verified file only. Checks are
# anchored to the real ARG/RUN lines (full-line comments are stripped first).
# DOCKERFILE may be overridden to point at a modified copy.

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DOCKERFILE="${DOCKERFILE:-${REPO_ROOT}/Dockerfile}"

fail_test() {
	echo "FAILED: $1"
	exit 1
}

# "<line number>:<text>" for every non-comment line.
CODE="$(awk '!/^[[:space:]]*#/ {print NR ":" $0}' "${DOCKERFILE}")"
code_lines() { printf '%s\n' "${CODE}"; }
line_of() { code_lines | grep -E -m1 -- "$1" | cut -d: -f1 || true; }

echo "Test: gh version is a semver build ARG"
code_lines | grep -qE '^[0-9]+:ARG GH_CLI_VERSION=[0-9]+\.[0-9]+\.[0-9]+$' ||
	fail_test "missing 'ARG GH_CLI_VERSION=<semver>'"
echo "PASSED"

echo "Test: one 64-hex sha256 per architecture (amd64 and arm64)"
HASHES="$(code_lines | grep -cE '^[0-9]+:[[:space:]]+GH_CLI_SHA256="[0-9a-f]{64}"; \\$' || true)"
[ "${HASHES}" -eq 2 ] || fail_test "expected 2 GH_CLI_SHA256 assignments of 64 hex chars, got ${HASHES}"
if code_lines | grep -E 'GH_CLI_SHA256=' | grep -vqE 'GH_CLI_SHA256="[0-9a-f]{64}"'; then
	fail_test "a GH_CLI_SHA256 value is not 64 lowercase hex characters"
fi
echo "PASSED"

echo "Test: the .deb is downloaded from the GitHub release"
DL="$(line_of 'curl .*-o /build/gh\.deb .*github\.com/cli/cli/releases/download/v\$\{GH_CLI_VERSION\}/gh_\$\{GH_CLI_VERSION\}_linux_')"
[ -n "${DL}" ] || fail_test "download line for /build/gh.deb not found"
echo "PASSED"

echo "Test: checksum is verified right after download, before the install"
# The line must end in `sha256sum -c -`: nothing (`|| true`, `; ...`) may mask
# or follow the verification on the same line.
SUM="$(line_of '^[0-9]+:[[:space:]]+echo "\$\{GH_CLI_SHA256\}  /build/gh\.deb" \| sha256sum -c -$')"
INST="$(line_of 'apt-get install .*/tmp/gh\.deb')"
[ -n "${SUM}" ] || fail_test "checksum verification of /build/gh.deb not found"
[ -n "${INST}" ] || fail_test "install of /tmp/gh.deb not found"
[ "${SUM}" -gt "${DL}" ] || fail_test "checksum is verified before the download"
[ "${INST}" -gt "${SUM}" ] || fail_test "install precedes the checksum verification"
echo "PASSED"

echo "Test: install uses the verified file from the downloader stage"
code_lines | grep -qE -- '--mount=type=bind,from=downloader,source=/build/gh\.deb,target=/tmp/gh\.deb' ||
	fail_test "install does not bind-mount the verified /build/gh.deb"
echo "PASSED"

echo "Test: no cli.github.com apt source or keyring is configured"
if code_lines | grep -qE 'cli\.github\.com|githubcli-archive-keyring|github-cli\.list'; then
	fail_test "stale apt repository/keyring configuration for gh"
fi
echo "PASSED"

echo "All gh CLI tests passed."
