#!/usr/bin/env bash
# OWASP Dependency-Check on go.mod, ported from platform-gincommon and
# platform-fastapicommon (same release, SHA-256, CVSS 7 threshold and rules).
#
# The Go analyzer is experimental: it lists the whole module graph and matches
# CPEs by name. Trivy and govulncheck stay the primary gates. Suppressions only
# in config/dependency-check-suppressions.xml (reason, owner, expiry).
#
# Needs java, go and NVD_API_KEY: without the key the NVD download takes hours.
# Usage: DEPCHECK_HOME=<dir> bash .github/scripts/dependency-check.sh
set -euo pipefail

VERSION="12.1.3"
SHA256="c79149ab46ce24b2c69d4734caa1afa4e62f128eec719733bb8f0eb406bdd0d6"
URL="https://github.com/dependency-check/DependencyCheck/releases/download/v${VERSION}/dependency-check-${VERSION}-release.zip"
CVSS_FAIL="${CVSS_FAIL:-7.0}"

if [ -z "${NVD_API_KEY:-}" ]; then
  echo "::error title=Dependency-Check::secret NVD_API_KEY is not set, so the NVD data cannot be downloaded in reasonable time"
  exit 1
fi

home="${DEPCHECK_HOME:-${RUNNER_TEMP:-/tmp}/dependency-check}"
mkdir -p "$home"
zip="$home/dc.zip"
dc="$home/dependency-check/bin/dependency-check.sh"
if [ ! -x "$dc" ]; then
  curl -fsSL --retry 3 -o "$zip" "$URL"
  echo "${SHA256}  ${zip}" | sha256sum -c -
  unzip -q -o "$zip" -d "$home"
fi

# The NVD API answers 5xx now and then. An update resumes from what is already
# in the data directory, so it is retried on its own before the scan.
updated=0
for attempt in 1 2 3 4; do
  if "$dc" --updateonly --nvdApiKey "$NVD_API_KEY" --nvdApiDelay 1000 --nvdMaxRetryCount 10 --data "$home/data"; then
    updated=1
    break
  fi
  echo "::warning title=Dependency-Check::NVD update attempt ${attempt} failed; retrying in 30 s"
  sleep 30
done
if [ "$updated" -ne 1 ]; then
  echo "::error title=Dependency-Check::the NVD data could not be updated after 4 attempts"
  exit 1
fi

mkdir -p target
exec "$dc" \
  --project tender-service \
  --scan go.mod \
  --enableExperimental \
  --noupdate \
  --failOnCVSS "$CVSS_FAIL" \
  --suppression config/dependency-check-suppressions.xml \
  --disableOssIndex \
  --data "$home/data" \
  --format HTML --format JSON \
  --out target
