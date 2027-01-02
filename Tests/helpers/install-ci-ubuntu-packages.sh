#!/usr/bin/env bash
set -euo pipefail

# These fixtures use only packages from the hosted Ubuntu runner's archive.
# Keep the existing Ubuntu mirrors and signing-key configuration.
sources=/etc/apt/sources.list.d/ubuntu.sources
test -s "$sources"
archive=(-o "Dir::Etc::sourcelist=$sources" -o 'Dir::Etc::sourceparts=-')
apt-get "${archive[@]}" update
apt-get "${archive[@]}" install --yes "$@"
