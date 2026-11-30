#!/usr/bin/env bash
# Fails when any binary named was built with the ocfp_testroots tag, which
# puts the public RFC 8032 test root in place of the shipped roots. A
# release never carries that tag. The check fails closed: a binary whose
# build information `go version -m` can't read fails it too.
# Usage: check-no-testroots.sh BINARY...
set -euo pipefail

if [ "$#" -eq 0 ]; then
  echo "usage: check-no-testroots.sh BINARY..." >&2
  exit 2
fi

status=0
for bin in "$@"; do
  if ! info="$(go version -m "$bin" 2>&1)"; then
    echo "REFUSED: go version -m could not read the build information of $bin" >&2
    status=1
    continue
  fi

  # A Go binary's build information always names its main module's path.
  if ! printf '%s\n' "$info" | grep -Eq '^[[:space:]]+path[[:space:]]'; then
    echo "REFUSED: go version -m printed no build information for $bin" >&2
    status=1
    continue
  fi

  if printf '%s\n' "$info" | grep -q 'ocfp_testroots'; then
    echo "REFUSED: $bin was built with the ocfp_testroots tag, so it trusts the public test root" >&2
    status=1
    continue
  fi

  echo "ok: $bin carries no test root"
done

exit "$status"
