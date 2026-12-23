#!/bin/sh
# Starts the bridge on its own. Honeycomb starts it its own way.
set -eu
cd /data
run() { su-exec "$UID:$GID" /usr/bin/honeycomb-wechat "$@"; }
chown -R "$UID:$GID" /data
if [ ! -f config.yaml ]; then
  run -c /data/config.yaml -e
  echo "Wrote /data/config.yaml. Fill it in, then start this again."
  exit
fi
if [ ! -f registration.yaml ]; then
  run -g -c /data/config.yaml -r /data/registration.yaml
  echo "Wrote /data/registration.yaml. Give it to your homeserver, then start this again."
  exit
fi
exec su-exec "$UID:$GID" /usr/bin/honeycomb-wechat -c /data/config.yaml
