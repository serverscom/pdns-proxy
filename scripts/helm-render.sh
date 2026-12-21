#!/usr/bin/env bash
# Renders a plain install manifest from the Helm chart, for users without Helm.
#
# Requires: helm >= 3, yq >= 4. TAG is the image tag (e.g. v1.2.3).
set -euo pipefail

ROOT="$(git rev-parse --show-toplevel)"
CHART="${1:-$ROOT/charts/pdns-proxy}"
OUTPUT="${ROOT}/pdns-proxy-deploy.yaml"
NAMESPACE="${NAMESPACE:-pdns-proxy}"

helm template pdns-proxy "$CHART" \
  --namespace "$NAMESPACE" \
  --set-string "image.tag=${TAG:?TAG is required}" \
  | yq ea '
      del(
        .metadata.labels."helm.sh/chart",
        .metadata.labels."app.kubernetes.io/managed-by",
        .spec.template.metadata.labels."helm.sh/chart",
        .spec.template.metadata.labels."app.kubernetes.io/managed-by"
      )
      | .metadata.namespace = "'"$NAMESPACE"'"
    ' -P - \
  | {
      echo "# Generated from charts/pdns-proxy (${TAG})."
      printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n' "$NAMESPACE"
      cat
    } \
  > "$OUTPUT"

echo "rendered $OUTPUT"
