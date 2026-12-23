# Honeycomb WeChat

A WeChat bridge for Matrix, built on [mautrix's bridgev2 framework](https://github.com/mautrix/go). It's made for [Honeycomb](https://github.com/errordlien/Honeycomb), and works on its own as well.

**It can't connect to WeChat yet.** The Matrix side is written and tested against a real Synapse, with a stand-in for WeChat. What's missing is the part that talks to WeChat itself.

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

## How it's laid out

- `pkg/wechat` says what the bridge needs from WeChat. A way into WeChat is one implementation of `wechat.Backend`.
- `pkg/wechat/wechattest` is the stand-in the tests use.
- `pkg/connector` is the Matrix side.
- `cmd/honeycomb-wechat` is the program.

## Tests

`tests/integration.sh` starts Synapse in Docker and runs the whole bridge against it. It needs host networking, so run it on Linux.

## Licence

AGPL-3.0, the same as Honeycomb. See [LICENSE](LICENSE).
