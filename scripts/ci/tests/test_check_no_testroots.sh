#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
SCRIPT="$REPO_ROOT/scripts/ci/check-no-testroots.sh"

new_sandbox
fake_cmd go 'printf "%s: go1.27.4\n\tpath\texample.com/cmd/ocfp\n\tbuild\t-tags=netgo\n\tbuild\tCGO_ENABLED=0\n" "$3"'
run_cmd bash "$SCRIPT" "$SANDBOX/ocfp"
assert_status 0 "a binary without the tag passes"
assert_calls_contain "go version -m $SANDBOX/ocfp" "reads the build information with go version -m"
assert_out_contains "carries no test root" "reports the binary as clean"

fake_cmd go 'printf "%s: go1.27.4\n\tpath\texample.com/cmd/ocfp\n\tbuild\t-tags=netgo,ocfp_testroots\n" "$3"'
run_cmd bash "$SCRIPT" "$SANDBOX/ocfp"
assert_status 1 "a binary with the tag fails"
assert_out_contains "REFUSED" "says it refused"
assert_out_contains "ocfp_testroots" "names the tag"

fake_cmd go 'echo "ocfp: not a Go executable" >&2; exit 1'
run_cmd bash "$SCRIPT" "$SANDBOX/ocfp"
assert_status 1 "fails closed when go version -m fails"
assert_out_contains "could not read" "says it could not read the binary"

fake_cmd go 'exit 0'
run_cmd bash "$SCRIPT" "$SANDBOX/ocfp"
assert_status 1 "fails closed when go version -m prints nothing"
assert_out_contains "no build information" "says it found no build information"

fake_cmd go 'case "$3" in *bad) printf "%s: go1.27.4\n\tpath\tx\n\tbuild\t-tags=ocfp_testroots\n" "$3";; *) printf "%s: go1.27.4\n\tpath\tx\n" "$3";; esac'
run_cmd bash "$SCRIPT" "$SANDBOX/good" "$SANDBOX/bad"
assert_status 1 "one tagged binary among several fails the check"
assert_out_contains "$SANDBOX/good carries no test root" "still checks every binary"

run_cmd bash "$SCRIPT"
assert_status 2 "no binary is a usage error"

# The real toolchain, when present, proves the script reads the build
# line that go version -m prints for a tagged build.
if command -v go >/dev/null 2>&1; then
  mod="$SANDBOX/mod"
  mkdir -p "$mod"
  printf 'module example.com/tagprobe\n\ngo 1.21\n' >"$mod/go.mod"
  printf 'package main\n\nfunc main() {}\n' >"$mod/main.go"
  (cd "$mod" && GOWORK=off GOFLAGS= go build -o "$SANDBOX/real-untagged" .)
  (cd "$mod" && GOWORK=off GOFLAGS= go build -tags ocfp_testroots -o "$SANDBOX/real-tagged" .)
  set +e
  OUT="$(bash "$SCRIPT" "$SANDBOX/real-untagged" 2>&1)"
  STATUS=$?
  set -e
  assert_status 0 "a real untagged build passes"
  set +e
  OUT="$(bash "$SCRIPT" "$SANDBOX/real-tagged" 2>&1)"
  STATUS=$?
  set -e
  assert_status 1 "a real tagged build fails"
fi

# This CLI is public, so the check's files never name the managing
# system. The name is spelled from its code points, so this file never
# holds it.
name="$(printf '\x63\x6f\x73\x6d\x6f\x73')"
named=0
for f in "$SCRIPT" "${BASH_SOURCE[0]}"; do
  if grep -qi -- "$name" "$f"; then
    named=1
  fi
done
if [ "$named" -eq 0 ]; then pass "the check's files never name the managing system"; else fail "the check's files never name the managing system"; fi

finish
