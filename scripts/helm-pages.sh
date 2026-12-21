#!/usr/bin/env bash
# Mirror the original release archives so previously published checksums stay valid.
set -euo pipefail

out=${1:?Usage: helm-pages.sh OUTPUT_DIRECTORY [REQUIRED_TAG]}
required=${2:-}
mkdir -p "$out"
if [[ -n $(ls -A "$out") ]]; then
  echo "Expected an empty output directory" >&2
  exit 1
fi

tags=$(gh api --paginate 'repos/{owner}/{repo}/releases?per_page=100' --jq '
  .[] | select(.draft == false and .prerelease == false) | .tag_name
')
while IFS= read -r tag; do
  [[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || continue
  archive="pdns-proxy-${tag#v}.tgz"
  gh release download "$tag" --pattern "$archive" --dir "$out"
  if [[ $required == "$tag" ]]; then required=""; fi
done <<< "$tags"

if [[ -n $required ]]; then
  echo "Release $required is not yet visible" >&2
  exit 1
fi
compgen -G "$out/*.tgz" >/dev/null || { echo "No released charts found" >&2; exit 1; }

helm repo index "$out"
# Helm can skip invalid packages and still exit successfully.
for file in "$out"/*.tgz; do
  grep -Fq -- "- ${file##*/}" "$out/index.yaml" || {
    echo "Missing ${file##*/} in Helm index" >&2
    exit 1
  }
done
cp charts/index.html "$out/index.html"
