# Honeycomb WeChat

A WeChat bridge for Matrix, built on [mautrix's bridgev2 framework](https://github.com/mautrix/go). It's made for [Honeycomb](https://github.com/errordlien/Honeycomb), and works on its own as well.

**It hasn't been used with a real WeChat account yet.** It's tested against a real Synapse, and against the real [agent-wechat](https://github.com/thisnick/agent-wechat) as far as that goes without signing in.

## How it connects

The bridge runs agent-wechat, a separate open-source program that signs in to WeChat the way a WeChat for Linux computer does. Your phone lists it as a logged-in computer, and stays your main WeChat. The bridge starts it, and only the bridge can talk to it.

WeChat allows one computer at a time, so signing in here can sign out WeChat on your desktop, and the other way around.

## What it does

- Logs in with a QR code you scan in WeChat, replacing the code when it expires.
- Gives each chat and group a room, with recent messages when the room is made and a catch-up after downtime.
- Carries text, pictures, videos, voice messages, files, stickers, replies, mentions, links and locations.
- Takes messages back in both directions. WeChat allows that for 2 minutes.
- Keeps "read" in step in both directions, and shows people that you're typing.
- Shows a note in place of anything it can't bridge, so nothing goes missing silently.
- Never resends a message that WeChat didn't confirm, because that could send it twice.

WeChat has no message editing or reactions, so neither does the bridge. A caption goes out as its own message after the picture, and a file sent as a reply arrives without its quote.

Each WeChat account gets its own room for every group, even when two people on your server are in the same one. Names you give your contacts in WeChat show only in your own rooms.

## The account risk

WeChat has no official way for other apps to read and send your personal chats, and its terms forbid unofficial clients. Any bridge can get the account restricted or banned.

If you can, try it with a spare account first.

## Running it

[Honeycomb](https://github.com/errordlien/Honeycomb) sets it up for you. On its own, it works like the [mautrix bridges](https://docs.mau.fi/bridges/go/setup.html?bridge=whatsapp): run `ghcr.io/errordlien/honeycomb-wechat` with a folder mounted at `/data`, fill in the `config.yaml` it writes, start it again, and give the `registration.yaml` it writes to your homeserver. The image is for 64-bit Intel and AMD computers.

`/data/wechat` holds the WeChat session. Anyone with those files can use the account.

## How it's laid out

- `pkg/wechat` says what the bridge needs from WeChat. A way into WeChat is one implementation of `wechat.Backend`.
- `pkg/wechat/wechattest` is the stand-in the tests use.
- `pkg/agentwechat` is the one that's used. It runs agent-wechat and talks to its HTTP API.
- `pkg/connector` is the Matrix side.
- `cmd/honeycomb-wechat` is the program.

## Tests

`tests/integration.sh` starts Synapse in Docker and runs the whole bridge against it. It needs host networking, so run it on Linux. `WX_BINARY=/path/to/wx go test -tags goolm ./pkg/agentwechat/` includes the checks against the real agent-wechat, and `tests/image.sh` checks the image.

## Licence

AGPL-3.0, the same as Honeycomb. See [LICENSE](LICENSE). The image includes agent-wechat, which has the MIT licence, in `third_party`.
