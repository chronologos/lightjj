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
# Portable to the macOS runner: no grep -P, no GNU-only sed -i.
set -euo pipefail

fixes=0
until out=$(nix build --no-link .# 2>&1); do
  spec=$(sed -nE '\#specified:[[:space:]]+sha256-#{s#.*specified:[[:space:]]+(sha256-[A-Za-z0-9+/=]+).*#\1#p;q;}' <<<"$out")
  got=$(sed -nE '\#got:[[:space:]]+sha256-#{s#.*got:[[:space:]]+(sha256-[A-Za-z0-9+/=]+).*#\1#p;q;}' <<<"$out")
  if [ -z "$spec" ] || [ -z "$got" ] || ! grep -qF "$spec" flake.nix || [ "$fixes" -ge 2 ]; then
    printf '%s\n' "$out" | tail -50
    echo "::error::nix build failed for a reason other than a stale hash in flake.nix"
    exit 1
  fi
  echo "hash drift: $spec -> $got"
  # '#' delimiter: SRI base64 contains '/' and '+', never '#'
  sed "s#${spec}#${got}#" flake.nix > flake.nix.tmp && mv flake.nix.tmp flake.nix
  fixes=$((fixes + 1))
done
echo "build OK after $fixes hash update(s)"
