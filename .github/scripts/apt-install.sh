#!/usr/bin/env bash
# Usage: apt-install.sh PACKAGE...
#
# Installs Ubuntu packages on a GitHub-hosted Linux runner: apt-get update,
# then apt-get install --no-install-recommends.
#
# A package source that fails to refresh doesn't fail the step. The runner
# image lists third-party sources next to Ubuntu's own (packages.microsoft.com
# among them), and `apt-get update` exits 100 when any one of them fails, even
# when every other source refreshed. packages.microsoft.com answered 403 for
# about ten minutes on 20 Dec 2026 and failed two Test jobs that install
# nothing from it. So a failed update is a warning, and the install goes on
# from the lists that did refresh: it still fails, as it should, when a
# package it needs can't be had.
#
# Options: retry a failed download (a mirror hiccup otherwise fails the job),
# and never stop at dpkg's prompt about a config file the image already has
# (DEBIAN_FRONTEND=noninteractive doesn't cover that prompt); keep the image's
# copy. DEBIAN_FRONTEND goes on sudo's command line: sudo's env_reset would
# drop it from the environment.
#
# Used by test.yml and jj-latest.yml.
set -euo pipefail

[ "$#" -gt 0 ] || { echo "usage: apt-install.sh PACKAGE..." >&2; exit 2; }

opts=(-o Acquire::Retries=3 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold)

if ! sudo apt-get update -qq "${opts[@]}"; then
  echo "::warning title=apt-get update::A package source failed to refresh (its error is above). Installing from the sources that did refresh; the install fails if one of its packages needs the source that didn't."
fi
sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends "${opts[@]}" "$@"
