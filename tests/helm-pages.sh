#!/usr/bin/env bash
# Exercise the release packages and Pages rebuild without contacting GitHub.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export PATH="$tmp:$PATH" RELEASES="$tmp/releases" KUBECONFIG="$tmp/kubeconfig"
mkdir "$RELEASES"
cat > "$tmp/gh" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  api) printf '%s\n' v0.3.0-rc.1 v0.2.0 v0.1.0 ;;
  release)
    [[ $2 == download && $4 == --pattern && $6 == --dir ]]
    cp "$RELEASES/$3/$5" "$7/"
    ;;
  *) exit 1 ;;
esac
MOCK
chmod +x "$tmp/gh"

for tag in v0.1.0 v0.2.0; do
  mkdir "$RELEASES/$tag"
  helm package charts/pdns-proxy --version "${tag#v}" --app-version "$tag" -d "$RELEASES/$tag"
done

bash scripts/helm-pages.sh "$tmp/site" v0.2.0
bash scripts/helm-pages.sh "$tmp/rebuilt"
cmp charts/index.html "$tmp/site/index.html"
for tag in v0.1.0 v0.2.0; do
  archive="pdns-proxy-${tag#v}.tgz"
  cmp "$RELEASES/$tag/$archive" "$tmp/site/$archive"
  cmp "$tmp/site/$archive" "$tmp/rebuilt/$archive"
  grep -Fq -- "- $archive" "$tmp/site/index.yaml"
  helm template smoke "$tmp/site/$archive" > "$tmp/manifest"
  grep -Fq "image: \"ghcr.io/serverscom/pdns-proxy:$tag\"" "$tmp/manifest"
done

if bash scripts/helm-pages.sh "$tmp/stale" v0.3.0 2>/dev/null; then
  echo "Accepted a stale index" >&2
  exit 1
fi
rm "$RELEASES/v0.1.0/pdns-proxy-0.1.0.tgz"
if bash scripts/helm-pages.sh "$tmp/missing" 2>/dev/null; then
  echo "Accepted a missing chart" >&2
  exit 1
fi
