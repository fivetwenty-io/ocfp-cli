#!/usr/bin/env bash
# Checks the Makefile's build-lab target, which builds the Linux amd64
# lab binary that trusts the public test root. It must carry the
# ocfp_testroots tag and a development version, and never a release one.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
MAKEFILE="$REPO_ROOT/Makefile"
CHECK="$REPO_ROOT/scripts/ci/check-no-testroots.sh"

new_sandbox
fake_cmd git 'case "$1" in describe) echo v9.9.9;; rev-parse) echo abc1234;; esac'
fake_cmd go 'case "$1" in version) echo "go version go1.27.4 linux/amd64"; exit 0;; env) exit 0;; esac
out=""; while [ $# -gt 0 ]; do [ "$1" = -o ] && out="$2"; shift; done
echo "env GOOS=$GOOS GOARCH=$GOARCH CGO=${CGO_ENABLED:-}" >>"$CALLS_FILE"
mkdir -p "$(dirname "$out")"; : >"$out"'
cd "$SANDBOX"

run_cmd make --no-print-directory -f "$MAKEFILE" build-lab
assert_status 0 "the lab build succeeds"
assert_calls_contain "-tags ocfp_testroots" "builds with the ocfp_testroots tag"
assert_calls_contain "-buildvcs=false" "builds without version control stamping, so the module version is (devel)"
assert_calls_contain "GOOS=linux GOARCH=amd64" "builds for linux/amd64"
assert_calls_contain "CGO=0" "disables cgo"
assert_calls_contain "-o build/ocfp-linux-amd64-lab" "writes build/ocfp-linux-amd64-lab"
assert_calls_contain "internal/version.Version=v9.9.9+testroots" "stamps a version marked +testroots"
assert_calls_contain "internal/version.GitCommit=abc1234" "stamps the commit with the standard ldflags"
assert_calls_contain "-s -w" "strips the binary like the standard build"
assert_calls_contain "build/ocfp-linux-amd64-lab ./cmd/ocfp" "builds the main package by its path, so Go records a module version"
assert_calls_lack "main.go" "never builds from a file list, which records no module version"
[ -f build/ocfp-linux-amd64-lab ] && pass "leaves the lab binary in build/" || fail "leaves the lab binary in build/"

: >"$CALLS"
run_cmd make --no-print-directory -f "$MAKEFILE" build-linux
assert_status 0 "the plain linux build succeeds"
assert_calls_lack "ocfp_testroots" "the plain linux build never carries the tag"
assert_calls_lack "+testroots" "the plain linux build stamps the plain version"

# The real toolchain, when present, runs the target's own recipe on a
# small module in a clean checkout at a release tag. Go would stamp that
# tag as the module version, so the binary proves that the recipe stamps
# a development version anyway, and that the release check refuses it.
if command -v go >/dev/null 2>&1 && command -v git >/dev/null 2>&1; then
  mod="$SANDBOX/mod"
  mkdir -p "$mod"
  printf 'module example.com/labprobe\n\ngo 1.21\n' >"$mod/go.mod"
  printf 'package main\n\nfunc main() {}\n' >"$mod/main.go"
  (
    cd "$mod"
    git init -q .
    git -c user.name=t -c user.email=t@example.com add -A
    git -c user.name=t -c user.email=t@example.com commit -q -m probe
    git -c user.name=t -c user.email=t@example.com tag v1.0.0
  )
  set +e
  OUT="$(cd "$mod" && GOWORK=off GOFLAGS= make --no-print-directory -f "$MAKEFILE" build-lab LAB_MAIN_PACKAGE=. 2>&1)"
  STATUS=$?
  set -e
  assert_status 0 "the recipe builds a real module"
  bin="$mod/build/ocfp-linux-amd64-lab"
  info="$(go version -m "$bin" 2>&1 || true)"
  if printf '%s\n' "$info" | grep -q -- '-tags=ocfp_testroots'; then pass "the real binary records the tag"; else fail "the real binary records the tag" "$info"; fi
  if printf '%s\n' "$info" | grep -Eq '^[[:space:]]+mod[[:space:]]+example.com/labprobe[[:space:]]+\(devel\)'; then
    pass "the real binary at a release tag still has the development version (devel)"
  else
    fail "the real binary at a release tag still has the development version (devel)" "$info"
  fi
  set +e
  OUT="$(bash "$CHECK" "$bin" 2>&1)"
  STATUS=$?
  set -e
  assert_status 1 "check-no-testroots.sh refuses the lab binary as a release"
fi

finish
