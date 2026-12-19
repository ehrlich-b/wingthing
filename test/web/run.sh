#!/bin/sh
# Browser E2E tier: shared-roost (org mode) canary in Docker.
# Run via `make e2e-web` — it cross-compiles wt and mock-agent for the
# docker host arch into this directory first. Plain docker, no compose,
# works on rootless docker.
set -e
cd "$(dirname "$0")"

if [ ! -x ./wt ] || [ ! -x ./claude ]; then
  echo "missing ./wt or ./claude — run: make e2e-web" >&2
  exit 2
fi

suite=${WT_WEB_E2E_SUITE:-all}
case "$suite" in
  all|org) ;;
  *) echo "unknown browser suite: $suite" >&2; exit 2 ;;
esac

out=${WT_WEB_E2E_OUT:-out}
mkdir -p "$out"
out=$(cd "$out" && pwd)
# Fresh export directory for each run; prior evidence stays available.
exports=$(mktemp -d "$out/exports.XXXXXX")
network=wt-web-net-$$
roost=wt-web-roost-$$
legacy=wt-web-roost-legacy-$$
hosted=wt-web-hosted-$$
cleanup() {
  docker rm -f "$roost" "$legacy" "$hosted" >/dev/null 2>&1 || true
  docker network rm "$network" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

echo "== building roost image =="
roost_image=$(docker build -q -f Dockerfile.roost .)
echo "== building e2e image =="
install_browser=1
if [ -n "${PLAYWRIGHT_BROWSERS_PATH:-}" ]; then
  test -d "$PLAYWRIGHT_BROWSERS_PATH"
  install_browser=0
fi
browser_image=$(docker build -q --build-arg INSTALL_BROWSER="$install_browser" -f Dockerfile.e2e ../..)
docker network create --internal "$network"

run_browser() {
  base=$1
  shift
  if [ "$install_browser" = 0 ]; then
    set -- --mount "type=bind,src=$PLAYWRIGHT_BROWSERS_PATH,dst=/ms-playwright,readonly" "$browser_image" "$@"
  else
    set -- "$browser_image" "$@"
  fi
  docker run --rm --network "$network" --user "$(id -u):$(id -g)" -e HOME=/tmp \
    -e ROOST_URL="$base" -e OUT_DIR=/out -v "$out:/out" "$@"
}

# The fixture's nested Linux jail requires namespace creation inside Docker.
docker run -d --name "$roost" --network "$network" --network-alias roost \
  --privileged \
  -v "$exports:/opt/wingthing/exports" \
  -e WT_BASE_URL=http://roost:8080 \
  -e GOOGLE_CLIENT_ID=canary-dummy-client \
  -e GOOGLE_CLIENT_SECRET=canary-dummy-secret \
  -e WT_ROOST_ALLOWED_EMAILS=alice@example.com,bob@example.com,carol@example.com \
  -e WT_JWT_SECRET=canary-jwt-secret-not-production \
  "$roost_image"

echo "== waiting for roost seed =="
seeded=0
i=0
while [ $i -lt 120 ]; do
  if docker exec "$roost" test -f /tmp/seeded 2>/dev/null; then seeded=1; break; fi
  if ! docker ps -q --filter "name=^/$roost$" | grep -q .; then break; fi
  sleep 2
  i=$((i+1))
done
if [ "$seeded" != "1" ]; then
  echo "ROOST_NEVER_SEEDED" >&2
  docker logs "$roost" > "$out/roost.log" 2>&1 || true
  docker rm -f "$roost" >/dev/null 2>&1 || true
  exit 1
fi
echo "== roost seeded, running e2e =="

set +e
run_browser http://roost:8080
E2E_RC=$?
set -e

docker logs "$roost" > "$out/roost.log" 2>&1 || true
docker rm -f "$roost" >/dev/null 2>&1 || true

if [ "$suite" = org ]; then
  echo "web e2e exit code: org=$E2E_RC (artifacts in $out)"
  exit "$E2E_RC"
fi

echo "== starting legacy org-mode compatibility canary =="
docker run -d --name "$legacy" --network "$network" --network-alias roost \
  --privileged \
  -e WT_BASE_URL=http://roost:8080 \
  -e GOOGLE_CLIENT_ID=canary-dummy-client \
  -e GOOGLE_CLIENT_SECRET=canary-dummy-secret \
  -e WT_JWT_SECRET=canary-jwt-secret-not-production \
  "$roost_image"

seeded=0
i=0
while [ $i -lt 120 ]; do
  if docker exec "$legacy" test -f /tmp/seeded 2>/dev/null; then seeded=1; break; fi
  if ! docker ps -q --filter "name=^/$legacy$" | grep -q .; then break; fi
  sleep 2
  i=$((i+1))
done
if [ "$seeded" = "1" ]; then
  set +e
  run_browser http://roost:8080 node /e2e/legacy-org.mjs
  LEGACY_ORG_RC=$?
  set -e
else
  echo "LEGACY_ORG_CANARY_NEVER_SEEDED" >&2
  LEGACY_ORG_RC=1
fi

docker logs "$legacy" > "$out/legacy-roost.log" 2>&1 || true
docker rm -f "$legacy" >/dev/null 2>&1 || true

echo "== starting hosted direct-only policy canary =="
docker run -d --name "$hosted" --network "$network" --network-alias hosted \
  -e WT_BASE_URL=http://hosted:8080 \
  -e GOOGLE_CLIENT_ID=canary-dummy-client \
  -e GOOGLE_CLIENT_SECRET=canary-dummy-secret \
  -e WT_JWT_SECRET=canary-jwt-secret-not-production \
  -e WT_RELAY_POLICY=direct-free \
  -e WT_RELAY_MIGRATION_BEFORE=2026-08-26T00:00:00Z \
  "$roost_image" /opt/canary/entry-direct.sh

seeded=0
i=0
while [ $i -lt 120 ]; do
  if docker exec "$hosted" test -f /tmp/seeded 2>/dev/null; then seeded=1; break; fi
  if ! docker ps -q --filter "name=^/$hosted$" | grep -q .; then break; fi
  sleep 2
  i=$((i+1))
done
if [ "$seeded" = "1" ]; then
  set +e
  run_browser http://hosted:8080 node /e2e/direct-only.mjs
  DIRECT_RC=$?
  set -e
else
  echo "HOSTED_DIRECT_CANARY_NEVER_SEEDED" >&2
  DIRECT_RC=1
fi

docker logs "$hosted" > "$out/direct.log" 2>&1 || true
docker rm -f "$hosted" >/dev/null 2>&1 || true
echo "web e2e exit codes: org=$E2E_RC legacy-org=$LEGACY_ORG_RC direct=$DIRECT_RC (artifacts in $out)"
if [ "$E2E_RC" -ne 0 ] || [ "$LEGACY_ORG_RC" -ne 0 ] || [ "$DIRECT_RC" -ne 0 ]; then exit 1; fi
