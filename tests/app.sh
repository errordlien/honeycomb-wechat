#!/usr/bin/env bash
# Starts real WeChat in the app container and checks that its login window can
# be read. No account is involved.
set -euo pipefail
cd "$(dirname "$0")/.."

name=honeycomb-wechat-app-test
trap 'docker rm -f $name >/dev/null 2>&1 || true' EXIT

docker build -q -t honeycomb-wechat-app:test app
if docker run --rm honeycomb-wechat-app:test 2>/dev/null; then
  echo "It started without a password." >&2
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
docker logs $name 2>&1 | grep -vE 'cpufreq|\.lock: File exists' | head -40
crashes() { docker exec $name sh -c 'ls /data/.xwechat/crashinfo/pending 2>/dev/null | wc -l'; }
echo "crash reports: $(crashes)"; sleep 20; echo "20 s later: $(crashes)"
docker top $name -eo pid,pcpu,etimes,args | cut -c1-200
docker rm -f $name >/dev/null
docker run -d --name $name --shm-size 1g --security-opt seccomp=unconfined -e VNC_PASSWORD=test-only honeycomb-wechat-app:test >/dev/null
sleep 60; echo "without seccomp: $(crashes)"; sleep 20; echo "20 s later: $(crashes)"
docker top $name -eo pid,pcpu,etimes,args | cut -c1-200
[ "${ok:-}" ]
