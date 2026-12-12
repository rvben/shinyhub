#!/usr/bin/env bash
# ci-apt-sources.sh removes the GitHub runner's packages.microsoft.com apt
# source before a job runs apt-get update.
#
# The hosted Ubuntu image lists Microsoft's repository next to the Ubuntu
# archive. No job installs anything from it, yet apt-get update fetches its
# index, and when that host answers 403 or stalls, the whole update fails:
# playwright install --with-deps then exits 100 or runs into the job timeout.
# Every package CI installs (browser libraries, nginx, shells, libsodium,
# the PostgreSQL client) comes from the Ubuntu archive, which stays.
#
# Runs on CI runners only; it needs root to move files under /etc/apt.
set -euo pipefail

aside=/etc/apt/sources.list.d.ci-disabled
moved=0
shopt -s nullglob
for f in /etc/apt/sources.list.d/*.list /etc/apt/sources.list.d/*.sources; do
  if grep -q 'packages\.microsoft\.com' "$f"; then
    sudo mkdir -p "$aside"
    sudo mv "$f" "$aside/"
    echo "ci-apt-sources: disabled $f"
    moved=$((moved + 1))
  fi
done

if [ -f /etc/apt/sources.list ] && grep -q '^[^#].*packages\.microsoft\.com' /etc/apt/sources.list; then
  sudo sed -i '/packages\.microsoft\.com/s/^/# ci-apt-sources: /' /etc/apt/sources.list
  echo "ci-apt-sources: commented out packages.microsoft.com in /etc/apt/sources.list"
  moved=$((moved + 1))
fi

if [ "$moved" -eq 0 ]; then
  echo "ci-apt-sources: no packages.microsoft.com source configured"
fi

# apt also refreshes localised descriptions, software centre and shell
# suggestions. Package installs, including Playwright, only need the indexes.
sudo tee /etc/apt/apt.conf.d/99ci-indexes >/dev/null <<'APT'
Acquire::Languages "none";
Acquire::IndexTargets::deb::DEP-11::DefaultEnabled "false";
Acquire::IndexTargets::deb::CNF::DefaultEnabled "false";
APT
