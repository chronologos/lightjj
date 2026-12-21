#!/usr/bin/env bash
# Build the flake, replacing stale fixed-output-derivation (FOD) hashes in
# flake.nix until it builds. Two hashes go stale when dependencies change:
#   - vendorHash      — Go module downloads (go.mod / go.sum)
#   - pnpmDeps.hash   — the pnpm store (frontend/pnpm-lock.yaml)
# nix reports only the first mismatch per build (pnpmDeps fails before
# vendorHash because the Go derivation copies the frontend output in
# postPatch), so each pass fixes one hash. Replacing the literal "specified"
# hash is unambiguous: the two pinned values are distinct real hashes.
#
# Leaves flake.nix modified (or not); the caller decides whether to commit.
# Used by update-nix-hashes.yml (commits the result to main) and nix.yml
# (pull requests: builds with the regenerated hashes, commits nothing).
# Each build goes through nix-build-retry.sh, which streams its output to the
# job log, builds again only when the binary cache was unreachable, and leaves
# the last attempt's output in $build_log for the parsing below.
# Portable to the macOS runner: no grep -P, no GNU-only sed -i.
set -euo pipefail

build_log=$(mktemp)
trap 'rm -f "$build_log"' EXIT

fixes=0
until "$(dirname "$0")/nix-build-retry.sh" "$build_log" --no-link .#; do
  out=$(<"$build_log")
  spec=$(sed -nE '\#specified:[[:space:]]+sha256-#{s#.*specified:[[:space:]]+(sha256-[A-Za-z0-9+/=]+).*#\1#p;q;}' <<<"$out")
  got=$(sed -nE '\#got:[[:space:]]+sha256-#{s#.*got:[[:space:]]+(sha256-[A-Za-z0-9+/=]+).*#\1#p;q;}' <<<"$out")
  if [ -z "$spec" ] || [ -z "$got" ] || ! grep -qF "$spec" flake.nix || [ "$fixes" -ge 2 ]; then
    # nix's error keeps only the last 25 lines of the failed build, which
    # usually cuts off the name of a failing test. Print the whole log.
    drv=$(sed -nE 's#.*nix log (/nix/store/[^[:space:]]+\.drv).*#\1#p' <<<"$out" | head -n 1)
    if [ -n "$drv" ]; then
      log=$(nix log "$drv" 2>&1) || true
      grep -E -- '--- FAIL|^FAIL|^panic:' <<<"$log" || true
      echo "::group::Full build log of $drv"
      printf '%s\n' "$log"
      echo "::endgroup::"
    fi
    echo "::error::nix build failed for a reason other than a stale hash in flake.nix"
    exit 1
  fi
  echo "hash drift: $spec -> $got"
  # '#' delimiter: SRI base64 contains '/' and '+', never '#'
  sed "s#${spec}#${got}#" flake.nix > flake.nix.tmp && mv flake.nix.tmp flake.nix
  fixes=$((fixes + 1))
done
echo "build OK after $fixes hash update(s)"
