#!/usr/bin/env bash
#
# Asks Maven Central whether a version of a library is published. Read-only.
#
# Usage: check-published.sh ARTIFACT_ID VERSION [GROUP_ID]
#
# Requests the version directory and the POM. The requests identify
# themselves, because Central answers HTTP 429 to the default User-Agent of
# some HTTP clients. Exits 0 only if both answer 200; 1 if either answers
# anything else (404 means not published, or not yet visible; 429 means
# throttled, not missing); 2 on bad usage.

set -euo pipefail

if [[ $# -lt 2 || $# -gt 3 ]]; then
  echo "Usage: check-published.sh ARTIFACT_ID VERSION [GROUP_ID]" >&2
  exit 2
fi

artifact="$1"
version="$2"
group="${3:-org.kiwiproject}"
base="https://repo1.maven.org/maven2/${group//.//}/${artifact}/${version}"
agent="kiwi-release-skill (+https://github.com/kiwiproject/kiwi-star-deployer)"

status() {
  local url="$1"
  curl -s -o /dev/null -w '%{http_code}' --max-time 20 -A "$agent" "$url" || true
}

dir_status="$(status "${base}/")"
pom_status="$(status "${base}/${artifact}-${version}.pom")"

echo "${group}:${artifact}:${version}"
echo "  version directory  ${dir_status}  ${base}/"
echo "  pom                ${pom_status}  ${base}/${artifact}-${version}.pom"

if [[ "$dir_status" == "200" && "$pom_status" == "200" ]]; then
  echo "published"
  exit 0
fi
if [[ "$dir_status" == "429" || "$pom_status" == "429" ]]; then
  echo "throttled by Central (HTTP 429): this says nothing about whether it is published"
else
  echo "not published, or not visible on Central yet"
fi
exit 1
