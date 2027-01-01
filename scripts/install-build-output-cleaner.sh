#!/usr/bin/env bash
#
# install-build-output-cleaner.sh — builds cmd/build-output-cleaner and installs
# it as ~/bin/build-output-cleaner here and on every machine named in
# BUILD_OUTPUT_CLEANER_HOSTS: SSH destinations, separated by spaces, in the
# environment or in ~/.config/healthcheck/settings.env. deploy.sh runs it. A
# machine that is off keeps its version until the next deploy.
set -euo pipefail
cd "$(dirname "$0")/.."
. scripts/lib/stores-behind-bridge.sh

made="$(mktemp -d)"
trap 'rm -rf "$made"' EXIT
CGO_ENABLED=0 go build -o "$made/build-output-cleaner" ./cmd/build-output-cleaner
mkdir -p "$HOME/bin"
install -m 755 "$made/build-output-cleaner" "$HOME/bin/build-output-cleaner"
echo "    build-output-cleaner installed here"
for host in $(healthcheck_setting BUILD_OUTPUT_CLEANER_HOSTS); do
  # Renamed into place, so that a run under way keeps the file it started from.
  if ssh -o BatchMode=yes -o ConnectTimeout=15 "$host" \
      'mkdir -p ~/bin && cat > ~/bin/build-output-cleaner.new && chmod 755 ~/bin/build-output-cleaner.new && mv ~/bin/build-output-cleaner.new ~/bin/build-output-cleaner' \
      < "$made/build-output-cleaner"; then
    echo "    build-output-cleaner installed on $host"
  else
    echo "    WARNING: $host did not take build-output-cleaner and keeps the version it has" >&2
  fi
done
