#!/usr/bin/env bash
# verify-pypi-install.sh <version>
#
# Installs exactly shinyhub==<version> from PyPI into a fresh venv and requires
# `shinyhub --version` to report it.
#
# PyPI's simple index, which pip resolves against, can list a new upload a
# minute or more after the upload returned 200. Only that answer ("no matching
# distribution" for exactly this version) is retried, every
# PYPI_RETRY_INTERVAL seconds until PYPI_WAIT_SECONDS have passed; any other
# install failure fails at once.
set -euo pipefail
VERSION="${1#v}"
WAIT="${PYPI_WAIT_SECONDS:-600}"
INTERVAL="${PYPI_RETRY_INTERVAL:-15}"
VENV="$(mktemp -d)"
trap 'rm -rf "$VENV"' EXIT
python -m venv "$VENV"

deadline=$((SECONDS + WAIT))
while :; do
  if LOG="$("$VENV/bin/pip" install --no-cache-dir --index-url https://pypi.org/simple/ "shinyhub==${VERSION}" 2>&1)"; then
    break
  fi
  if ! grep -qF "No matching distribution found for shinyhub==${VERSION}" <<<"$LOG"; then
    echo "$LOG"
    echo "::error::installing shinyhub==${VERSION} from PyPI failed"
    exit 1
  fi
  if ((SECONDS >= deadline)); then
    echo "$LOG"
    echo "::error::shinyhub==${VERSION} was not installable from the PyPI simple index within ${WAIT}s"
    exit 1
  fi
  echo "shinyhub==${VERSION} is not on the PyPI simple index yet; retrying in ${INTERVAL}s"
  sleep "$INTERVAL"
done

OUT="$("$VENV/bin/shinyhub" --version)"
echo "Installed binary reported: ${OUT}"
echo "${OUT}" | grep -qF "${VERSION}" \
  || { echo "::error::shinyhub --version printed '${OUT}', not ${VERSION}"; exit 1; }
