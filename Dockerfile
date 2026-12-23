FROM golang:1.27.5-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG COMMIT=unknown
RUN go build -tags goolm -trimpath -o /out/honeycomb-wechat \
      -ldflags "-s -w -X main.Tag=v$(cat VERSION) -X main.Commit=$COMMIT -X 'main.BuildTime=$(date -Iseconds)'" \
      ./cmd/honeycomb-wechat

# agent-wechat logs in to WeChat. The version and its checksum change together,
# after running the tests against the new one.
FROM debian:trixie-slim AS wx
ADD --checksum=sha256:a76482b15bac2394f5addf859071ff26405f08e781e89a5507aeda55378aa489 --chmod=755 \
    https://github.com/thisnick/agent-wechat/releases/download/v4.13.0/wx-v4.13.0-linux-x64-gnu /wx

FROM debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl ffmpeg gosu \
 && rm -rf /var/lib/apt/lists/* \
 && ln -s /usr/sbin/gosu /usr/local/bin/su-exec
COPY --from=wx /wx /usr/bin/wx
COPY third_party /usr/share/doc/third_party
COPY LICENSE /usr/share/doc/honeycomb-wechat/LICENSE
COPY --from=build /out/honeycomb-wechat /usr/bin/honeycomb-wechat
COPY docker-run.sh /docker-run.sh
ENV UID=1337 GID=1337
WORKDIR /data
VOLUME /data
EXPOSE 29318
CMD ["/docker-run.sh"]
