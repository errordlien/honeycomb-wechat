#!/usr/bin/env bash
# Starts real WeChat in the app container and checks that its login window can
# be read. No account is involved.
set -euo pipefail
cd "$(dirname "$0")/.."

name=honeycomb-wechat-app-test
trap 'docker rm -f $name $name-guard >/dev/null 2>&1 || true' EXIT

docker build -q -t honeycomb-wechat-app:test app
refusal=$(timeout 20 docker run --name $name-guard honeycomb-wechat-app:test 2>&1 || true)
if ! grep -q 'Set VNC_PASSWORD' <<<"$refusal"; then
  echo "It didn't refuse to start without a password." >&2
  exit 1
fi
docker run -d --name $name --shm-size 1g -e VNC_PASSWORD=test-only honeycomb-wechat-app:test >/dev/null
for _ in $(seq 60); do
  if out=$(docker exec $name wechat-probe 2>&1) && grep -q 'showing' <<<"$out"; then
    ok=1
    break
  fi
  sleep 3
done
sleep 5
docker exec $name wechat-probe || true
docker logs $name 2>&1 | grep -vE 'cpufreq|crashinfo' | tail -20
[ "${ok:-}" ]
[ "$(docker inspect -f '{{.State.Running}}' $name)" = true ]
curl -fsS "http://$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' $name):6080/vnc.html" >/dev/null
docker exec $name pkill x11vnc
for _ in $(seq 10); do
  [ "$(docker inspect -f '{{.State.Running}}' $name)" = false ] && exit 0
  sleep 1
done
echo "It kept running without its screen." >&2
exit 1
