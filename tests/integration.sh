#!/usr/bin/env bash
# Runs the bridge against a real Synapse in Docker, with WeChat played by
# pkg/wechat/wechattest. Needs Docker with host networking, and ports 18008
# and 29318 free.
set -euo pipefail
cd "$(dirname "$0")/.."

image=${SYNAPSE_IMAGE:-matrixdotorg/synapse:v1.167.1}
name=honeycomb-wechat-test
dir=$(mktemp -d)
cleanup() {
  status=$?
  [ $status -eq 0 ] || docker logs --tail 60 $name 2>&1 || true
  docker rm -f $name >/dev/null 2>&1 || true
  rm -rf "$dir"
  exit $status
}
trap cleanup EXIT

mkdir "$dir/synapse"
cat > "$dir/synapse/homeserver.yaml" <<YAML
server_name: test.local
report_stats: false
registration_shared_secret: test-secret
macaroon_secret_key: test-macaroon
form_secret: test-form
signing_key_path: /tmp/signing.key
media_store_path: /tmp/media
trusted_key_servers: []
database: {name: sqlite3, args: {database: ":memory:"}}
listeners:
  - {port: 18008, type: http, bind_addresses: [127.0.0.1], resources: [{names: [client]}]}
app_service_config_files: [/data/bridge.yaml, /data/doublepuppet.yaml]
rc_login:
  address: {per_second: 1000, burst_count: 1000}
  account: {per_second: 1000, burst_count: 1000}
rc_message: {per_second: 1000, burst_count: 1000}
YAML
cat > "$dir/synapse/bridge.yaml" <<'YAML'
id: wechat
url: http://127.0.0.1:29318
as_token: test-as
hs_token: test-hs
sender_localpart: wechat-sender
rate_limited: false
receive_ephemeral: true
de.sorunome.msc2409.push_ephemeral: true
namespaces:
  users:
    - {regex: '^@wechatbot:test\.local$', exclusive: true}
    - {regex: '^@wechat_.+:test\.local$', exclusive: true}
YAML
cat > "$dir/synapse/doublepuppet.yaml" <<'YAML'
id: doublepuppet
url: null
as_token: test-dp
hs_token: test-dp-hs
sender_localpart: doublepuppet
rate_limited: false
namespaces:
  users: [{regex: '@.*:test\.local', exclusive: false}]
YAML
chmod -R a+rX "$dir"

docker rm -f $name >/dev/null 2>&1 || true
docker run -d --name $name --network host -v "$dir/synapse:/data:ro" --entrypoint sh "$image" -c '
  python -m synapse.app.homeserver -c /data/homeserver.yaml --generate-keys &&
  exec python -m synapse.app.homeserver -c /data/homeserver.yaml' >/dev/null
for _ in $(seq 60); do
  curl -fsS http://127.0.0.1:18008/health >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS http://127.0.0.1:18008/health >/dev/null

WECHAT_TEST_DIR="$dir" go test -tags goolm,integration -count=1 -timeout 4m ./tests/ "$@"
