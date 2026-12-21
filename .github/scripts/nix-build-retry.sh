#!/usr/bin/env bash
# Usage: nix-build-retry.sh LOG [nix build arguments...]
#
# Runs `nix build ARGS`, streaming its output (stdout and stderr together) to
# the job log and keeping a copy of the last attempt's output in LOG for the
# caller to parse. Exits with the last attempt's status.
#
# A blip at cache.nixos.org must not fail a build. Nix 2.36 never retries a
# timed-out transfer, and a binary cache whose nix-cache-info probe failed
# ("disabling binary cache ...") stays out of that nix process for good: it
# then plans to build the whole toolchain from source, which cannot work,
# since stage0-posix's sources come only from the cache. A new nix process
# probes the cache again. So when a failed attempt's output says the cache was
# disabled, wait 75 s for the network and build again, twice at most. Any
# other failure (a stale hash, a compile error, a failing test) returns at
# once, with its output in LOG.
#
# Used by every flake build in CI: nix.yml's build step, update-nix-hashes.yml's
# final build, and regen-nix-hashes.sh (which reads LOG for the hash mismatch).
# Portable to the macOS runner's bash 3.2.
set -uo pipefail

log=${1:?usage: nix-build-retry.sh LOG [nix build arguments...]}
shift

attempt=1
while :; do
  nix build "$@" 2>&1 | tee "$log"
  status=$?
  [ "$status" -eq 0 ] && exit 0
  if [ "$attempt" -ge 3 ] || ! grep -q 'disabling binary cache' "$log"; then
    exit "$status"
  fi
  echo "::warning title=Nix binary cache unreachable::Attempt $attempt could not reach the binary cache; building again in 75 seconds."
  sleep 75
  attempt=$((attempt + 1))
done
