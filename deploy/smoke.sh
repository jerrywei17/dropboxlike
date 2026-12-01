#!/usr/bin/env bash
# Smoke test against a running deployment reached on localhost (compose,
# `make k8s-forward` or `make demo-forward`), design.md §12.8: a new account,
# two devices, files in both directions, a delete, and a multi-block file.
#   deploy/smoke.sh [CLIENT_BINARY]
set -euo pipefail

client=${1:-bin/client}
http=${SMOKE_HTTP:-http://localhost:8080}
notify=${SMOKE_NOTIFY_HTTP:-http://localhost:8081}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

curl -fsS "$http/readyz" >/dev/null
curl -fsS "$notify/readyz" >/dev/null
curl -fsS "$http/" | grep -qi '<html' || { echo "web app not served at $http/"; exit 1; }

export DBX_PASSWORD=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
email="smoke-$(date +%s)-$RANDOM@example.com"
c() { local dev=$1; shift; "$client" --config-dir "$work/cfg-$dev" "$@"; }
c A register --email "$email" >/dev/null
for dev in A B; do
  c "$dev" login --password --email "$email" --device-name "smoke-$dev" --token-store file >/dev/null
  mkdir -p "$work/$dev"
done
sync() { c "$1" sync --once --log-level warn "$work/$1"; }
tree() { (cd "$work/$1" && find . -type f -print0 | sort -z | xargs -0r sha256sum); }
same() {
  if [[ "$(tree A)" != "$(tree B)" ]]; then
    echo "FAIL: $1"; diff <(tree A) <(tree B) || true; exit 1
  fi
  echo "ok: $1"
}

mkdir -p "$work/A/docs"
echo "hello from A" >"$work/A/docs/a.txt"
head -c 12000000 /dev/urandom >"$work/A/big.bin" # several FastCDC blocks
sync A; sync B
same "A → B (including a multi-block file)"

echo "edited on B" >"$work/B/docs/a.txt"
echo "new on B" >"$work/B/b.txt"
rm "$work/B/big.bin"
sync B; sync A
same "B → A (edit, add, delete)"
[[ ! -e $work/A/big.bin ]] || { echo "FAIL: delete did not reach A"; exit 1; }
echo "smoke test passed"
