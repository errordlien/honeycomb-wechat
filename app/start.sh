#!/bin/bash
# Starts the virtual screen, the accessibility bus, WeChat, and a password
# protected web page that shows the screen.
set -euo pipefail

VNC_PASSWORD=${VNC_PASSWORD:-}
if [ ${#VNC_PASSWORD} -lt 8 ]; then
  echo "Set VNC_PASSWORD to at least 8 characters. Whoever opens the screen can use your WeChat." >&2
  exit 1
fi

case $(uname -m) in
  x86_64) arch=x86_64 ;;
  aarch64) arch=arm64 ;;
  *) echo "WeChat has no build for $(uname -m) that this image can use." >&2; exit 1 ;;
esac

app=/data/app
if [ -n "${WECHAT_SHA256:-}" ] && [ -d $app ] && [ "$(cat $app/sha256 2>/dev/null)" != "$WECHAT_SHA256" ]; then
  echo "The WeChat in this volume isn't the one WECHAT_SHA256 names, so it's downloaded again."
  rm -rf $app
fi
if [ ! -x $app/opt/wechat/wechat ]; then
  url=https://dldir1v6.qq.com/weixin/Universal/Linux/WeChatLinux_$arch.deb
  echo "Downloading WeChat from $url"
  rm -rf $app.new && mkdir -p $app.new
  curl -fsSL --proto '=https' --connect-timeout 20 --speed-limit 10000 --speed-time 60 --retry 3 -o $app.new/wechat.deb "$url"
  sum=$(sha256sum $app.new/wechat.deb | cut -d' ' -f1)
  echo "WeChat $(dpkg-deb -f $app.new/wechat.deb Version), SHA-256 $sum"
  if [ -n "${WECHAT_SHA256:-}" ] && [ "$sum" != "$WECHAT_SHA256" ]; then
    echo "That isn't the file WECHAT_SHA256 names, so it won't be used." >&2
    exit 1
  fi
  dpkg-deb -x $app.new/wechat.deb $app.new
  rm $app.new/wechat.deb
  echo "$sum" > $app.new/sha256
  rm -rf $app && mv $app.new $app
fi

export XDG_RUNTIME_DIR=/tmp/runtime
mkdir -p -m 700 $XDG_RUNTIME_DIR
rm -f /tmp/.X1-lock /tmp/.X11-unix/X1
# WeChat's coordinates are for 96 dots per inch, and Xvfb's default isn't that.
Xvfb :1 -screen 0 1280x900x24 -dpi 96 -nolisten tcp &
for _ in $(seq 50); do xdpyinfo >/dev/null 2>&1 && break; sleep 0.2; done
xdpyinfo >/dev/null || { echo "The virtual screen didn't start." >&2; exit 1; }

eval "$(dbus-launch --sh-syntax)"
echo "export DBUS_SESSION_BUS_ADDRESS='$DBUS_SESSION_BUS_ADDRESS'" > $XDG_RUNTIME_DIR/env
/usr/libexec/at-spi-bus-launcher --launch-immediately &
sleep 1
dbus-send --session --print-reply --dest=org.a11y.Bus /org/a11y/bus \
  org.freedesktop.DBus.Properties.Set string:org.a11y.Status string:IsEnabled variant:boolean:true >/dev/null
openbox &

# VNC uses only the first 8 characters of a password.
x11vnc -storepasswd "$VNC_PASSWORD" $XDG_RUNTIME_DIR/vnc >/dev/null 2>&1
x11vnc -display :1 -localhost -forever -shared -quiet -rfbauth $XDG_RUNTIME_DIR/vnc -rfbport 5901 -o $XDG_RUNTIME_DIR/x11vnc.log &
websockify --web /usr/share/novnc 6080 127.0.0.1:5901 >/dev/null &

export QT_ACCESSIBILITY=1 QT_LINUX_ACCESSIBILITY_ALWAYS_ON=1
while true; do
  $app/opt/wechat/wechat || true
  echo "WeChat closed. Starting it again in 10 seconds."
  sleep 10
done &

# WeChat restarts by itself above. Nothing works without the others, so the
# container stops when one of them does.
wait -n || true
echo "Part of the virtual screen stopped, so the container is stopping." >&2
tail -n 5 $XDG_RUNTIME_DIR/x11vnc.log >&2 || true
exit 1
