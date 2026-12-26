#!/usr/bin/env bash
set -euo pipefail
# shellcheck disable=SC2016 # the fakes expand their own variables
# shellcheck source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
SCRIPT="$REPO_ROOT/scripts/ci/install-release-tools.sh"

new_sandbox
# The fake uname makes every host a Linux runner, and the fake curl writes
# an archive that holds both tools where the real ones have them. The fake
# sha256sum passes only a line that names a digest listed in
# $SANDBOX/good, and the script's own digests go there first.
fake_cmd uname 'case "$1" in -s) echo Linux;; -m) echo "${FAKE_MACHINE:-x86_64}";; esac'
fake_cmd curl 'while [ $# -gt 0 ]; do [ "$1" = -o ] && out="$2"; shift; done
mkdir -p "$SANDBOX/tree/go/bin"; echo tool >"$SANDBOX/tree/go/bin/go"; echo tool >"$SANDBOX/tree/goreleaser"
tar -czf "$out" -C "$SANDBOX/tree" .'
fake_cmd sha256sum 'read -r digest _; grep -qx "$digest" "$SANDBOX/good"'
sed -n 's/^ *[a-z]*_sha256=//p' "$SCRIPT" >"$SANDBOX/good"
export GITHUB_PATH="$SANDBOX/path"

run_cmd bash "$SCRIPT" "$SANDBOX/tools" go goreleaser
assert_status 0 "installs both tools"
assert_calls_contain "https://go.dev/dl/go1.27.5.linux-amd64.tar.gz" "downloads Go from go.dev"
assert_calls_contain "/v2.18.3/goreleaser_Linux_x86_64.tar.gz" "downloads the pinned GoReleaser"
if [ -f "$SANDBOX/tools/go/go/bin/go" ] && [ -f "$SANDBOX/tools/goreleaser/goreleaser" ]; then
  pass "both tools are where the path says"
else
  fail "both tools are where the path says"
fi
if [ "$(cat "$GITHUB_PATH")" = "$SANDBOX/tools/go/go/bin
$SANDBOX/tools/goreleaser/." ]; then
  pass "adds both directories to the job's path"
else
  fail "adds both directories to the job's path" "$(cat "$GITHUB_PATH")"
fi

run_cmd bash "$SCRIPT" "$SANDBOX/tools" go
assert_status 1 "refuses a tool that is already there"

FAKE_MACHINE=aarch64 run_cmd bash "$SCRIPT" "$SANDBOX/arm" go
assert_status 0 "installs on arm64"
assert_calls_contain "go1.27.5.linux-arm64.tar.gz" "downloads the arm64 archive"

: >"$SANDBOX/good"
: >"$GITHUB_PATH"
run_cmd bash "$SCRIPT" "$SANDBOX/changed" goreleaser
assert_status 1 "refuses an archive with another digest"
assert_out_contains "does not have the pinned SHA-256" "says why"
if [ ! -e "$SANDBOX/changed" ] && [ ! -s "$GITHUB_PATH" ]; then
  pass "unpacks nothing from a refused archive"
else
  fail "unpacks nothing from a refused archive"
fi

run_cmd bash "$SCRIPT" "$SANDBOX/other" gh
assert_status 2 "a tool with no pin is a usage error"
run_cmd bash "$SCRIPT" "$SANDBOX/other"
assert_status 2 "no tool is a usage error"

fake_cmd curl 'exit 22'
run_cmd bash "$SCRIPT" "$SANDBOX/failed" go
assert_status 22 "a failed download fails the install"

go_version="$(sed -n 's/^go_version=//p' "$SCRIPT")"
if grep -q "go-version: '$go_version'" "$REPO_ROOT/.github/workflows/ci.yml" && grep -qx "go $go_version" "$REPO_ROOT/go.mod"; then
  pass "releases use the Go version of ci.yml and go.mod"
else
  fail "releases use the Go version of ci.yml and go.mod" "the script has $go_version"
fi

finish
