#!/usr/bin/env bash
# Makes a cluster reachable on the same localhost ports as `make up`
# (design.md §12.7 "入口"): api 8080 (web, REST) and 8443 (gRPC), notify
# 8081, and for local MinIO 9000 (presigned URLs name localhost:9000).
#   KUBE_CONTEXT=... deploy/k8s/forward.sh local|demo
# Stop compose (`make down`) and host-run roles first: they use these ports.
set -euo pipefail

overlay=${1:?usage: forward.sh local|demo}
: "${KUBE_CONTEXT:?set KUBE_CONTEXT to the kubectl context of the target cluster}"
fw=(svc/api:8080 svc/api:8443 svc/notify:8081)
[[ $overlay == local ]] && fw+=(svc/minio:9000)

# Stop the loops and their kubectl children together.
trap 'trap - EXIT INT TERM; kill 0 2>/dev/null' EXIT INT TERM
for f in "${fw[@]}"; do
  # Restart a forward when it drops (a pod restart ends it).
  (
    while true; do
      kubectl --context "$KUBE_CONTEXT" -n dbx port-forward "${f%%:*}" "${f##*:}" >/dev/null || true
      sleep 1
    done
  ) &
done
echo "forwarding ${fw[*]} on localhost; web at http://localhost:8080 (Ctrl-C to stop)"
wait
