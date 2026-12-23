# WeChat for Linux on a virtual screen, with accessibility on so that software
# can read the window. WeChat itself isn't in the image: it's Tencent's to
# hand out, so the container downloads it from them the first time it starts.
FROM debian:trixie-slim

RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      at-spi2-core ca-certificates curl dbus dbus-x11 fonts-noto-cjk fonts-noto-color-emoji \
      gir1.2-atspi-2.0 novnc openbox procps python3-gi tini websockify x11-utils x11vnc xvfb \
      libasound2t64 libatk1.0-0t64 libatk-bridge2.0-0t64 libatomic1 libcairo2 libcups2t64 libdbus-1-3 libdrm2 \
      libegl1 libfontconfig1 libfreetype6 libgbm1 libgl1 libglib2.0-0t64 libgtk-3-0t64 \
      libnspr4 libnss3 libpango-1.0-0 libpulse0 libsm6 libice6 libtiff6 libx11-xcb1 \
      libxcb-cursor0 libxcb-glx0 libxcb-icccm4 libxcb-image0 libxcb-keysyms1 libxcb-randr0 \
      libxcb-render-util0 libxcb-render0 libxcb-shape0 libxcb-shm0 libxcb-sync1 \
      libxcb-util1 libxcb-xfixes0 libxcb-xinerama0 libxcb-xkb1 libxcomposite1 libxdamage1 \
      libxkbcommon-x11-0 libxkbcommon0 libxrandr2 libxss1 libxtst6 \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 10001 --create-home --home-dir /data wechat

COPY start.sh /usr/local/bin/start-wechat
COPY probe.py /usr/local/bin/wechat-probe
RUN chmod 755 /usr/local/bin/start-wechat /usr/local/bin/wechat-probe

USER wechat
WORKDIR /data
VOLUME /data
EXPOSE 6080
ENV HOME=/data LANG=C.UTF-8 DISPLAY=:1
ENTRYPOINT ["/usr/bin/tini", "-g", "--", "/usr/local/bin/start-wechat"]
