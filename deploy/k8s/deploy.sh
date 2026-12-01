#!/usr/bin/env bash
# Deploys an overlay (design.md §12.8):
#   deploy/k8s/deploy.sh local|demo IMAGE
# KUBE_CONTEXT names the cluster (required, so a deploy never lands on
# whatever kubectl happens to point at). demo also needs GCP_PROJECT: its
# secrets are read from Secret Manager there.
#
# Order: dependencies (PostgreSQL, Redis, config, secrets) → the migrate Job,
# awaited → everything else → wait for the rollouts.
set -euo pipefail

overlay=${1:?usage: deploy.sh local|demo IMAGE}
image=${2:?usage: deploy.sh local|demo IMAGE}
: "${KUBE_CONTEXT:?set KUBE_CONTEXT to the kubectl context of the target cluster}"
here=$(cd "$(dirname "$0")" && pwd)
ns=dbx
k() { kubectl --context "$KUBE_CONTEXT" "$@"; }

rendered=$(mktemp)
trap 'rm -f "$rendered"' EXIT
# The base names the image "dbx-server"; put the real one in.
kubectl kustomize "$here/overlays/$overlay" | sed -E "s#^( *image: )dbx-server\$#\1${image}#" >"$rendered"

echo "==> dependencies"
k apply -f "$rendered" -l 'app.kubernetes.io/component notin (server,migrate)'

if [[ $overlay == demo ]]; then
  : "${GCP_PROJECT:?set GCP_PROJECT for demo}"
  secret() { gcloud secrets versions access latest --project "$GCP_PROJECT" --secret "$1"; }
  pg_password=$(secret dbx-postgres-password)
  jwt_key=$(secret dbx-jwt-signing-key)
  # The password is alphanumeric (Terraform's random_password, special =
  # false), so it needs no escaping in the URL.
  k -n "$ns" create secret generic dbx-postgres \
    --from-literal=POSTGRES_PASSWORD="$pg_password" --dry-run=client -o yaml | k apply -f -
  k -n "$ns" create secret generic dbx-secrets \
    --from-literal=DBX_DATABASE_URL="postgres://dbx:${pg_password}@postgres:5432/dbx" \
    --from-literal=DBX_JWT_SIGNING_KEY="$jwt_key" --dry-run=client -o yaml | k apply -f -
fi

k -n "$ns" rollout status statefulset/postgres --timeout=5m

echo "==> migrate"
k -n "$ns" delete job dbx-migrate --ignore-not-found --wait
k apply -f "$rendered" -l app.kubernetes.io/component=migrate
if ! k -n "$ns" wait job/dbx-migrate --for=condition=complete --timeout=5m; then
  k -n "$ns" logs job/dbx-migrate --tail=50 || true
  exit 1
fi

echo "==> servers"
k apply -f "$rendered"
for d in api notify worker; do
  k -n "$ns" rollout status "deployment/$d" --timeout=5m
done
echo "deployed $image to $overlay ($KUBE_CONTEXT)"
