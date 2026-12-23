# Honeycomb WeChat

A WeChat bridge for Matrix, built on [mautrix's bridgev2 framework](https://github.com/mautrix/go). It's made for [Honeycomb](https://github.com/errordlien/Honeycomb), and works on its own as well.

**It can't connect to WeChat yet.** The Matrix side is written and tested against a real Synapse, with a stand-in for WeChat. The connection will drive the real WeChat for Linux app, and `app` holds the first piece of that.

## What the Matrix side does

- Logs in with a QR code you scan in WeChat, replacing the code when it expires.
- Gives each chat and group a room, with recent messages when the room is made and a catch-up after downtime.
- Carries text, pictures, videos, voice messages, files, stickers, replies, links and locations.
- Takes messages back in both directions. WeChat allows that for 2 minutes.
- Keeps "read" in step in both directions.
- Shows a note in place of anything it can't bridge, so nothing goes missing silently.
- Never resends a message that WeChat didn't confirm, because that could send it twice.

WeChat has no message editing or reactions, so neither does the bridge. A caption goes out as its own message after the picture, and a file sent as a reply arrives without its quote.

Each WeChat account gets its own room for every group, even when two people on your server are in the same one. Names you give your contacts in WeChat show only in your own rooms.

## The account risk

WeChat has no official way for other apps to read and send your personal chats, and its terms forbid unofficial clients. Any bridge can get the account restricted or banned.

## Reporting what WeChat exposes

Before the connection can be written, someone has to look inside a signed-in WeChat window. This runs WeChat in a container and prints an outline of the window, with names and messages masked. Only their length and punctuation, and the names of WeChat's own buttons, stay readable.

```sh
docker build -t honeycomb-wechat-app "https://github.com/errordlien/honeycomb-wechat.git#main:app"
PASSWORD=$(openssl rand -base64 6); echo "Password: $PASSWORD"
docker run -d --name wechat-app --shm-size 1g -p YOUR-SERVER-IP:6080:6080 \
  -v wechat-app:/data -e VNC_PASSWORD="$PASSWORD" honeycomb-wechat-app
```

Put in your server's address on your home network. Then open `http://YOUR-SERVER-IP:6080/vnc.html`, sign in to WeChat by QR code, and open a chat. Then run:

```sh
docker exec wechat-app wechat-probe
```

Whoever opens that page with the password can use your WeChat, and the page isn't encrypted, so never use an address that the internet can reach.

Mini programs and articles don't open in the container. They need Docker's system call filter turned off, and the bridge doesn't use them.

`docker rm -f wechat-app && docker volume rm wechat-app` removes it all. Then sign the device out on your phone, in WeChat's settings.

## How it's laid out

- `pkg/wechat` says what the bridge needs from WeChat. A way into WeChat is one implementation of `wechat.Backend`.
- `pkg/wechat/wechattest` is the stand-in the tests use.
- `pkg/connector` is the Matrix side.
- `cmd/honeycomb-wechat` is the program.
- `app` runs WeChat for Linux on a virtual screen. WeChat isn't in the image; the container downloads it from Tencent when it first starts.

## Tests

`tests/integration.sh` starts Synapse in Docker and runs the whole bridge against it. It needs host networking, so run it on Linux. `tests/app.sh` starts real WeChat and checks that its login window can be read, without an account.

## Licence

AGPL-3.0, the same as Honeycomb. See [LICENSE](LICENSE).
