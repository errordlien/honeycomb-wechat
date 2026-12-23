//go:build integration

// Package tests runs the whole bridge against a real Synapse. Start it with
// tests/integration.sh.
package tests

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/errordlien/honeycomb-wechat/pkg/connector"
	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
	"github.com/errordlien/honeycomb-wechat/pkg/wechat/wechattest"
)

const (
	synapse = "http://127.0.0.1:18008"
	bridge  = "http://127.0.0.1:29318"
	groupID = "123@chatroom"
)

var (
	me    = &wechat.Contact{ID: "wxid_me", Nickname: "Me", Alias: "me-alias"}
	alice = &wechat.Contact{ID: "wxid_Alice", Nickname: "Alice", Remark: "Alice from work", Alias: "alice88"}
	bob   = &wechat.Contact{ID: "wxid_bob", Nickname: "Bob"}
)

type env struct {
	t    *testing.T
	fake *wechattest.Fake
	user *mautrix.Client
}

func TestBridge(t *testing.T) {
	fake := wechattest.New(me)
	fake.AddContact(alice)
	fake.AddContact(bob)
	fake.AddGroup(&wechat.Group{ID: groupID, Name: "Lunch", OwnerID: bob.ID, Members: []wechat.GroupMember{
		{ID: me.ID}, {ID: alice.ID, Nickname: "Al"}, {ID: bob.ID},
	}})
	start := time.Now().Add(-time.Hour)
	fake.AddHistory(
		&wechat.Message{ID: "1", ChatID: alice.ID, SenderID: alice.ID, Time: start, Kind: wechat.KindText, Text: "old one"},
		&wechat.Message{ID: "2", ChatID: alice.ID, SenderID: me.ID, Time: start.Add(time.Minute), Kind: wechat.KindText, Text: "old reply"},
	)

	user := register(t, "errol")
	register(t, "sam")
	startBridge(t, fake)
	e := &env{t, fake, user}
	e.cancelledLogin()
	e.login()

	var dm id.RoomID
	t.Run("a new chat makes a room with its history", func(t *testing.T) {
		live := &wechat.Message{ID: "3", ChatID: alice.ID, SenderID: alice.ID, Time: time.Now(), Kind: wechat.KindText, Text: "hello <b>"}
		fake.AddHistory(live)
		fake.Emit(live)
		dm = e.room(t, "@wechat_wxid___alice:test.local")
		e.message(t, dm, "hello <b>")
		if got := e.bodies(t, dm); strings.Join(got, "|") != "old one|old reply|hello <b>" {
			t.Fatalf("room has %q", got)
		}
		var name event.RoomNameEventContent
		must(t, user.StateEvent(t.Context(), dm, event.StateRoomName, "", &name))
		if name.Name != "Alice from work" {
			t.Errorf("room is called %q", name.Name)
		}
		profile, err := user.GetDisplayName(t.Context(), "@wechat_wxid___alice:test.local")
		must(t, err)
		if profile.DisplayName != "Alice" {
			t.Errorf("a private remark leaked into the shared name %q", profile.DisplayName)
		}
		if evt := e.message(t, dm, "old reply"); evt.Sender != user.UserID {
			t.Errorf("own message shown as %s", evt.Sender)
		}
	})
	if dm == "" {
		t.FailNow()
	}

	t.Run("text and replies go out", func(t *testing.T) {
		target := e.message(t, dm, "hello <b>")
		e.send(t, dm, &event.MessageEventContent{MsgType: event.MsgText, Body: "hi", RelatesTo: (&event.RelatesTo{}).SetReplyTo(target.ID)})
		e.call(t, `text wxid_Alice "hi" reply=3`)
	})

	t.Run("an echo of a sent message isn't repeated", func(t *testing.T) {
		fake.Emit(&wechat.Message{ID: "7001", ChatID: alice.ID, SenderID: me.ID, Time: time.Now(), Kind: wechat.KindText, Text: "hi"})
		fake.Emit(&wechat.Message{ID: "10", ChatID: alice.ID, SenderID: alice.ID, Time: time.Now(), Kind: wechat.KindText, Text: "after echo"})
		e.message(t, dm, "after echo")
		if n := e.count(t, dm, "hi"); n != 1 {
			t.Fatalf("%d copies of the message", n)
		}
	})

	t.Run("a picture with a caption becomes two messages, once", func(t *testing.T) {
		up, err := user.UploadBytes(t.Context(), []byte("png-bytes"), "image/png")
		must(t, err)
		e.send(t, dm, &event.MessageEventContent{MsgType: event.MsgImage, Body: "look", FileName: "a.png", URL: up.ContentURI.CUString(), Info: &event.FileInfo{MimeType: "image/png"}})
		e.call(t, "image wxid_Alice a.png 9 bytes")
		e.call(t, `text wxid_Alice "look" reply=`)
		for _, m := range []string{"7002", "7003"} {
			fake.Emit(&wechat.Message{ID: m, ChatID: alice.ID, SenderID: me.ID, Time: time.Now(), Kind: wechat.KindText, Text: "echo"})
		}
		fake.Emit(&wechat.Message{ID: "11", ChatID: alice.ID, SenderID: alice.ID, Time: time.Now(), Kind: wechat.KindText, Text: "nice"})
		e.message(t, dm, "nice")
		if n := e.count(t, dm, "echo"); n != 0 {
			t.Fatalf("%d echoes came back", n)
		}
	})

	t.Run("deleting it takes back both", func(t *testing.T) {
		_, err := user.RedactEvent(t.Context(), dm, e.message(t, dm, "look").ID)
		must(t, err)
		e.call(t, "recall wxid_Alice 7002")
		e.call(t, "recall wxid_Alice 7003")
	})

	t.Run("a picture whose caption fails still counts as sent", func(t *testing.T) {
		up, err := user.UploadBytes(t.Context(), []byte("png-bytes"), "image/png")
		must(t, err)
		fake.FailTexts(fmt.Errorf("%w: timeout", wechat.ErrUncertain))
		e.send(t, dm, &event.MessageEventContent{MsgType: event.MsgImage, Body: "half", FileName: "b.png", URL: up.ContentURI.CUString(), Info: &event.FileInfo{MimeType: "image/png"}})
		e.call(t, "image wxid_Alice b.png 9 bytes")
		e.call(t, `text wxid_Alice "half" reply=`)
		e.messageContaining(t, dm, "didn't confirm the text")
		fake.FailTexts(nil)
		_, err = user.RedactEvent(t.Context(), dm, e.message(t, dm, "half").ID)
		must(t, err)
		e.call(t, "recall wxid_Alice 7004")
	})

	t.Run("text that's too long is refused", func(t *testing.T) {
		e.send(t, dm, &event.MessageEventContent{MsgType: event.MsgText, Body: strings.Repeat("字", 2001)})
		e.messageContaining(t, dm, "longer than 2000")
		e.quiet(t)
	})

	t.Run("messages from while it was disconnected are caught up", func(t *testing.T) {
		fake.Emit(&wechat.ConnectionEvent{Err: errors.New("network down")})
		now := time.Now().Truncate(time.Second).Add(time.Second)
		live := &wechat.Message{ID: "12", ChatID: alice.ID, SenderID: alice.ID, Time: now, Kind: wechat.KindText, Text: "before the drop"}
		fake.Emit(live)
		e.message(t, dm, "before the drop")
		fake.AddHistory(live,
			&wechat.Message{ID: "7003", ChatID: alice.ID, SenderID: me.ID, Time: now, Kind: wechat.KindText, Text: "echo"},
			&wechat.Message{ID: "13", ChatID: alice.ID, SenderID: alice.ID, Time: now, Kind: wechat.KindText, Text: "same second"})
		fake.Emit(&wechat.ConnectionEvent{})
		e.message(t, dm, "same second")
		if e.count(t, dm, "before the drop") != 1 || e.count(t, dm, "echo") != 0 {
			t.Fatalf("catch-up repeated something: %q", e.bodies(t, dm))
		}
	})

	t.Run("a send WeChat never confirmed is reported and not repeated", func(t *testing.T) {
		fake.FailSends(fmt.Errorf("%w: timeout", wechat.ErrUncertain))
		e.send(t, dm, &event.MessageEventContent{MsgType: event.MsgText, Body: "maybe"})
		e.call(t, `text wxid_Alice "maybe" reply=`)
		e.messageContaining(t, dm, "didn't confirm")
		fake.FailSends(nil)
		e.quiet(t)
	})

	t.Run("stickers go out as stickers", func(t *testing.T) {
		up, err := user.UploadBytes(t.Context(), []byte("gif-bytes"), "image/gif")
		must(t, err)
		_, err = user.SendMessageEvent(t.Context(), dm, event.EventSticker, &event.MessageEventContent{
			Body: "wave", URL: up.ContentURI.CUString(), Info: &event.FileInfo{MimeType: "image/gif"},
		})
		must(t, err)
		e.call(t, "sticker wxid_Alice wave 9 bytes")
		e.quiet(t)
	})

	t.Run("recalls work both ways", func(t *testing.T) {
		mine := e.message(t, dm, "hi")
		_, err := user.RedactEvent(t.Context(), dm, mine.ID)
		must(t, err)
		e.call(t, "recall wxid_Alice 7001")

		theirs := e.message(t, dm, "after echo")
		fake.Emit(&wechat.RecallEvent{ChatID: alice.ID, MessageID: "10", SenderID: alice.ID, Time: time.Now()})
		e.eventually(t, "redaction", func() bool {
			evt, err := user.GetEvent(t.Context(), dm, theirs.ID)
			return err == nil && evt.Unsigned.RedactedBecause != nil
		})
	})

	t.Run("reading a chat marks it read on WeChat", func(t *testing.T) {
		must(t, user.MarkRead(t.Context(), dm, e.message(t, dm, "nice").ID))
		e.call(t, "read wxid_Alice")
	})

	t.Run("media, links and things the bridge can't show", func(t *testing.T) {
		fake.AddFile("20", &wechat.File{Data: []byte("ogg-bytes"), MIME: "audio/ogg"})
		for _, m := range []*wechat.Message{
			{ID: "20", Kind: wechat.KindVoice, Duration: 3 * time.Second},
			{ID: "21", Kind: wechat.KindFile, FileName: "gone.pdf"},
			{ID: "22", Kind: wechat.KindLink, Link: &wechat.Link{URL: "javascript:alert(1)", Title: "Bad"}},
			{ID: "23", Kind: wechat.KindOther, Text: "a red packet"},
			{ID: "24", Kind: wechat.KindText, Text: "yes", ReplyTo: "999", QuotedText: "never bridged"},
		} {
			m.ChatID, m.SenderID, m.Time = alice.ID, alice.ID, time.Now()
			fake.Emit(m)
		}
		quoted := e.messageContaining(t, dm, "never bridged")
		if !strings.HasSuffix(quoted.Content.AsMessage().Body, "yes") {
			t.Errorf("quote is %q", quoted.Content.AsMessage().Body)
		}
		var voice *event.MessageEventContent
		for _, evt := range e.messages(t, dm) {
			if c := evt.Content.AsMessage(); c.MsgType == event.MsgAudio {
				voice = c
			}
		}
		if voice == nil || voice.MSC3245Voice == nil || voice.Info.Duration != 3000 {
			t.Errorf("voice message is %+v", voice)
		}
		e.messageContaining(t, dm, "gone.pdf has expired")
		e.messageContaining(t, dm, "A red packet. Open WeChat")
		if link := e.messageContaining(t, dm, "javascript:").Content.AsMessage(); strings.Contains(link.FormattedBody, "href") {
			t.Errorf("unsafe link is clickable: %s", link.FormattedBody)
		}
	})

	t.Run("groups", func(t *testing.T) {
		fake.Emit(&wechat.Message{ID: "30", ChatID: groupID, SenderID: bob.ID, Time: time.Now(), Kind: wechat.KindText, Text: "lunch?"})
		room := e.room(t, "@wechat_wxid__bob:test.local")
		var name event.RoomNameEventContent
		must(t, user.StateEvent(t.Context(), room, event.StateRoomName, "", &name))
		if name.Name != "Lunch" {
			t.Errorf("group is called %q", name.Name)
		}
		e.message(t, room, "lunch?")
	})

	t.Run("group mentions, typing and WeChat's own lines", func(t *testing.T) {
		room := e.room(t, "@wechat_wxid__bob:test.local")
		e.send(t, room, &event.MessageEventContent{MsgType: event.MsgText, Body: "Bob: noon", Mentions: &event.Mentions{UserIDs: []id.UserID{"@wechat_wxid__bob:test.local"}}})
		e.call(t, `text 123@chatroom "Bob: noon" reply= mentions=[wxid_bob]`)

		fake.Emit(&wechat.Message{ID: "31", ChatID: groupID, SenderID: bob.ID, Time: time.Now(), Kind: wechat.KindText, Text: "@Me ok", MentionsMe: true})
		if m := e.message(t, room, "@Me ok").Content.AsMessage().Mentions; m == nil || !m.Has(user.UserID) {
			t.Errorf("mentions are %+v", m)
		}
		fake.Emit(&wechat.Message{ID: "32", ChatID: groupID, SenderID: wechat.TeamID, Time: time.Now(), Kind: wechat.KindNotice, Text: "Alice joined"})
		if evt := e.message(t, room, "Alice joined"); evt.Content.AsMessage().MsgType != event.MsgNotice {
			t.Errorf("WeChat's line is a %s", evt.Content.AsMessage().MsgType)
		}

		_, err := user.UserTyping(t.Context(), dm, true, 10*time.Second)
		must(t, err)
		e.call(t, "typing wxid_Alice true")
		_, err = user.UserTyping(t.Context(), dm, false, 0)
		must(t, err)
		e.call(t, "typing wxid_Alice false")
	})

	t.Run("a picture can answer a message", func(t *testing.T) {
		up, err := user.UploadBytes(t.Context(), []byte("png-bytes"), "image/png")
		must(t, err)
		e.send(t, dm, &event.MessageEventContent{MsgType: event.MsgImage, Body: "b.png", URL: up.ContentURI.CUString(), Info: &event.FileInfo{MimeType: "image/png"},
			RelatesTo: (&event.RelatesTo{}).SetReplyTo(e.message(t, dm, "nice").ID)})
		e.call(t, "image wxid_Alice b.png 9 bytes reply=11")
	})

	t.Run("a group whose members haven't loaded keeps the ones it has", func(t *testing.T) {
		room := e.room(t, "@wechat_wxid__bob:test.local")
		fake.AddGroup(&wechat.Group{ID: groupID, Name: "Late lunch"})
		fake.Emit(&wechat.GroupEvent{GroupID: groupID})
		e.eventually(t, "the new name", func() bool {
			var name event.RoomNameEventContent
			return user.StateEvent(t.Context(), room, event.StateRoomName, "", &name) == nil && name.Name == "Late lunch"
		})
		time.Sleep(500 * time.Millisecond)
		members, err := user.JoinedMembers(t.Context(), room)
		must(t, err)
		if _, ok := members.Joined["@wechat_wxid__bob:test.local"]; !ok {
			t.Error("Bob was taken out")
		}
	})

	t.Run("adverts from official accounts stay out", func(t *testing.T) {
		before := len(e.joined(t))
		fake.Emit(&wechat.Message{ID: "40", ChatID: "gh_shop", SenderID: "gh_shop", Time: time.Now(), Kind: wechat.KindText, Text: "sale"})
		time.Sleep(time.Second)
		if after := len(e.joined(t)); after != before {
			t.Errorf("rooms went from %d to %d", before, after)
		}
	})

	t.Run("being signed out asks for a new login", func(t *testing.T) {
		fake.Emit(&wechat.ConnectionEvent{Err: fmt.Errorf("kicked: %w", wechat.ErrLoggedOut)})
		e.eventually(t, "BAD_CREDENTIALS", func() bool {
			return strings.Contains(string(e.provision(t, "GET", "whoami", nil)), "BAD_CREDENTIALS")
		})
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func request(t *testing.T, method, url, token string, body any) (int, []byte) {
	t.Helper()
	data, err := json.Marshal(body)
	must(t, err)
	req, err := http.NewRequestWithContext(t.Context(), method, url, bytes.NewReader(data))
	must(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	must(t, err)
	return resp.StatusCode, out
}

func register(t *testing.T, name string) *mautrix.Client {
	t.Helper()
	url := synapse + "/_synapse/admin/v1/register"
	_, out := request(t, "GET", url, "", nil)
	var nonce struct{ Nonce string }
	must(t, json.Unmarshal(out, &nonce))
	mac := hmac.New(sha1.New, []byte("test-secret"))
	fmt.Fprintf(mac, "%s\x00%s\x00pass\x00notadmin", nonce.Nonce, name)
	code, out := request(t, "POST", url, "", map[string]any{
		"nonce": nonce.Nonce, "username": name, "password": "pass", "admin": false, "mac": hex.EncodeToString(mac.Sum(nil)),
	})
	if code != 200 {
		t.Fatalf("register: %d %s", code, out)
	}
	var login mautrix.RespLogin
	must(t, json.Unmarshal(out, &login))
	client, err := mautrix.NewClient(synapse, login.UserID, login.AccessToken)
	must(t, err)
	return client
}

func startBridge(t *testing.T, fake *wechattest.Fake) {
	dir := os.Getenv("WECHAT_TEST_DIR")
	path := filepath.Join(dir, "config.yaml")
	config, err := yaml.Marshal(map[string]any{
		"homeserver": map[string]any{"address": synapse, "domain": "test.local"},
		"appservice": map[string]any{
			"address": bridge, "hostname": "127.0.0.1", "port": 29318, "id": "wechat",
			"as_token": "test-as", "hs_token": "test-hs",
			"username_template": "wechat_{{.}}", "bot": map[string]any{"username": "wechatbot"},
		},
		"database":      map[string]any{"type": "sqlite3-fk-wal", "uri": "file:" + filepath.Join(dir, "bridge.db") + "?_txlock=immediate"},
		"bridge":        map[string]any{"permissions": map[string]any{"test.local": "user"}},
		"provisioning":  map[string]any{"shared_secret": "test-provisioning-secret"},
		"network":       map[string]any{"initial_chats": 20},
		"double_puppet": map[string]any{"secrets": map[string]any{"test.local": "as_token:test-dp"}},
		"backfill":      map[string]any{"enabled": true, "max_initial_messages": 50, "max_catchup_messages": 50},
		"logging":       map[string]any{"min_level": "debug", "writers": []any{map[string]any{"type": "stdout", "format": "pretty"}}},
	})
	must(t, err)
	must(t, os.WriteFile(path, config, 0o600))
	m := &mxmain.BridgeMain{Name: "honeycomb-wechat", Version: "0.0.1", Connector: &connector.Connector{Backend: fake}}
	m.InitVersion("test", "test", "test")
	// PreInit would read the test binary's own flags.
	m.ConfigPath = path
	m.LoadConfig()
	m.Init()
	m.Start()
	t.Cleanup(m.Stop)
}

func (e *env) cancelledLogin() {
	t := e.t
	e.fake.States <- wechat.LoginState{QR: "http://weixin.qq.com/x/zero"}
	var s struct {
		LoginID string `json:"login_id"`
	}
	must(t, json.Unmarshal(e.provision(t, "POST", "login/start/qr", nil), &s))
	e.provision(t, "POST", "login/cancel/"+s.LoginID, nil)
	e.call(t, "cancel login")
}

// login goes through the same steps Honeycomb's login page does.
func (e *env) login() {
	t := e.t
	type step struct {
		LoginID string                      `json:"login_id"`
		StepID  string                      `json:"step_id"`
		Type    string                      `json:"type"`
		Display struct{ Type, Data string } `json:"display_and_wait"`
	}
	parse := func(data []byte) (s step) {
		must(t, json.Unmarshal(data, &s))
		return
	}
	e.fake.States <- wechat.LoginState{QR: "http://weixin.qq.com/x/one"}
	s := parse(e.provision(t, "POST", "login/start/qr", nil))
	if s.Display.Data != "http://weixin.qq.com/x/one" {
		t.Fatalf("first step is %+v", s)
	}
	loginID := s.LoginID
	wait := func(state wechat.LoginState) step {
		e.fake.States <- state
		return parse(e.provision(t, "POST", "login/step/"+loginID+"/"+s.StepID+"/display_and_wait", nil))
	}
	if s = wait(wechat.LoginState{QR: "http://weixin.qq.com/x/two"}); s.Display.Data != "http://weixin.qq.com/x/two" {
		t.Fatalf("expired QR code gave %+v", s)
	}
	if s = wait(wechat.LoginState{Scanned: true}); s.Display.Type != "nothing" {
		t.Fatalf("scan gave %+v", s)
	}
	if s = wait(wechat.LoginState{Account: me}); s.Type != "complete" {
		t.Fatalf("approval gave %+v", s)
	}
	e.eventually(t, "CONNECTED", func() bool {
		return strings.Contains(string(e.provision(t, "GET", "whoami", nil)), `"CONNECTED"`)
	})
}

func (e *env) provision(t *testing.T, method, path string, body any) []byte {
	t.Helper()
	code, out := request(t, method, bridge+"/_matrix/provision/v3/"+path+"?user_id="+string(e.user.UserID), "test-provisioning-secret", body)
	if code != 200 {
		t.Fatalf("%s: %d %s", path, code, out)
	}
	return out
}

func (e *env) eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 100 {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (e *env) call(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-e.fake.Calls:
		if got != want {
			t.Fatalf("WeChat was asked to %q, not %q", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("WeChat was never asked to %q", want)
	}
}

func (e *env) quiet(t *testing.T) {
	t.Helper()
	select {
	case got := <-e.fake.Calls:
		t.Fatalf("WeChat was also asked to %q", got)
	case <-time.After(2 * time.Second):
	}
}

func (e *env) joined(t *testing.T) []id.RoomID {
	t.Helper()
	resp, err := e.user.JoinedRooms(t.Context())
	must(t, err)
	return resp.JoinedRooms
}

// room waits for a room with someone in it.
func (e *env) room(t *testing.T, member id.UserID) (found id.RoomID) {
	t.Helper()
	e.eventually(t, "a room with "+string(member), func() bool {
		for _, room := range e.joined(t) {
			resp, err := e.user.JoinedMembers(t.Context(), room)
			if err != nil {
				continue
			}
			if _, ok := resp.Joined[member]; ok {
				found = room
				return true
			}
		}
		return false
	})
	return
}

func (e *env) messages(t *testing.T, room id.RoomID) []*event.Event {
	t.Helper()
	resp, err := e.user.Messages(t.Context(), room, "", "", mautrix.DirectionBackward, nil, 200)
	must(t, err)
	var out []*event.Event
	for i := len(resp.Chunk) - 1; i >= 0; i-- {
		evt := resp.Chunk[i]
		if evt.Type == event.EventMessage && evt.Unsigned.RedactedBecause == nil {
			_ = evt.Content.ParseRaw(evt.Type)
			out = append(out, evt)
		}
	}
	return out
}

func (e *env) bodies(t *testing.T, room id.RoomID) (out []string) {
	t.Helper()
	for _, evt := range e.messages(t, room) {
		out = append(out, evt.Content.AsMessage().Body)
	}
	return
}

func (e *env) count(t *testing.T, room id.RoomID, body string) (n int) {
	t.Helper()
	for _, b := range e.bodies(t, room) {
		if b == body {
			n++
		}
	}
	return
}

func (e *env) find(t *testing.T, room id.RoomID, what string, match func(string) bool) (found *event.Event) {
	t.Helper()
	e.eventually(t, fmt.Sprintf("message %q", what), func() bool {
		for _, evt := range e.messages(t, room) {
			if match(evt.Content.AsMessage().Body) {
				found = evt
				return true
			}
		}
		return false
	})
	return
}

func (e *env) message(t *testing.T, room id.RoomID, body string) *event.Event {
	t.Helper()
	return e.find(t, room, body, func(b string) bool { return b == body })
}

func (e *env) messageContaining(t *testing.T, room id.RoomID, part string) *event.Event {
	t.Helper()
	return e.find(t, room, part, func(b string) bool { return strings.Contains(b, part) })
}

func (e *env) send(t *testing.T, room id.RoomID, content *event.MessageEventContent) {
	t.Helper()
	_, err := e.user.SendMessageEvent(context.WithoutCancel(t.Context()), room, event.EventMessage, content)
	must(t, err)
}
