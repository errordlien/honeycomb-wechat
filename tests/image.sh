#!/usr/bin/env bash
# Checks the image the way Honeycomb uses it, then runs the bridge's checks of
# agent-wechat against the program inside it.
#   tests/image.sh honeycomb-wechat:test
set -euo pipefail
cd "$(dirname "$0")/.."
image=$1
dir=$(mktemp -d)
name=honeycomb-wechat-image-test
trap 'docker rm -f $name >/dev/null 2>&1 || true; rm -rf "$dir"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

echo "== The example config"
mkdir -m 777 "$dir/out"
docker run --rm --user "$(id -u)" -v "$dir/out:/out" --entrypoint /usr/bin/honeycomb-wechat "$image" -e -c /out/example.yaml
grep -q 'binary: wx' "$dir/out/example.yaml" || fail "no agent_wechat section"

echo "== The version matches"
docker run --rm --entrypoint /usr/bin/honeycomb-wechat "$image" --version | tee "$dir/version"
grep -q "$(cat VERSION)" "$dir/version" && ! grep -q '+dev' "$dir/version" || fail "it isn't $(cat VERSION)"

echo "== What it needs is there, for a user that isn't root"
docker run --rm --entrypoint su-exec "$image" 991:991 sh -c '
  id -u | grep -qx 991 && wx --version && ffprobe -version >/dev/null && ffmpeg -v error -encoders | grep -q libopus && curl --version >/dev/null' ||
  fail "something is missing"

echo "== agent-wechat"
docker create --name $name "$image" >/dev/null
docker cp -q $name:/usr/bin/wx "$dir/wx"
WX_BINARY="$dir/wx" go test -tags goolm -count=1 -run TestRealProgram -v ./pkg/agentwechat/ | tee "$dir/log"
grep -q -- '--- PASS: TestRealProgram' "$dir/log"
