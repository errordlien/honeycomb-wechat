package agentwechat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
	"github.com/rs/zerolog"

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

var outgoingPNG = wechat.OutgoingMedia{Kind: wechat.KindImage, Data: pngOf(image.NewRGBA(image.Rect(0, 0, 40, 30))), MIME: "image/png", FileName: "a.png"}

func pngOf(img image.Image) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

// fakeDaemon answers like agent-wechat, from a table of "METHOD path".
type fakeDaemon struct {
	t      *testing.T
	server *httptest.Server
	events chan string

	mu      sync.Mutex
	answers map[string][]answer
	calls   []string
}

type answer struct {
	status int
	body   any
}

func newFake(t *testing.T) (*fakeDaemon, *Backend) {
	f := &fakeDaemon{t: t, events: make(chan string, 16), answers: make(map[string][]answer)}
	f.server = httptest.NewServer(f)
	t.Cleanup(f.server.Close)
	return f, newBackend(newAPI(f.server.URL, "secret"), zerolog.New(zerolog.NewTestWriter(t)), t.TempDir())
}

// on sets the answers to a request. The last one repeats.
func (f *fakeDaemon) on(request string, answers ...answer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[request] = answers
}

func ok(body string) answer { return answer{200, json.RawMessage(body)} }
func fail(status int, code string) answer {
	return answer{status, map[string]any{"error": map[string]string{"code": code}}}
}

func (f *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer secret" {
		f.t.Error("a request came without the token")
	}
	name := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/v1/")
	if strings.HasSuffix(name, "/events/stream") {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": connected\n\n")
		w.(http.Flusher).Flush()
		for {
			select {
			case evt := <-f.events:
				if evt == "" {
					return
				}
				_, _ = io.WriteString(w, evt+"\n\n")
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	call := name
	if r.Method != "GET" && !strings.HasSuffix(name, "/uploads") {
		call += " " + string(body)
	}
	f.calls = append(f.calls, call)
	list := f.answers[name]
	if len(list) > 1 {
		f.answers[name] = list[1:]
	}
	f.mu.Unlock()
	if len(list) == 0 {
		list = []answer{fail(404, "not_found")}
	}
	if data, isRaw := list[0].body.([]byte); isRaw {
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Type", http.DetectContentType(data))
		_, _ = w.Write(data)
		return
	}
	w.WriteHeader(list[0].status)
	_ = json.NewEncoder(w).Encode(list[0].body)
}

func (f *fakeDaemon) called(part string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.Contains(c, part) {
			return true
		}
	}
	return false
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 100 {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

const me = `{"id":"acc-1","alias":null,"authenticated":true,"connection":"online","ownUsername":"wxid_me"}`

func TestLogin(t *testing.T) {
	f, b := newFake(t)
	matrix, err := qrcode.NewQRCodeWriter().Encode("http://weixin.qq.com/x/abc", gozxing.BarcodeFormat_QR_CODE, 300, 300, nil)
	if err != nil {
		t.Fatal(err)
	}
	code := image.NewGray(image.Rect(0, 0, 300, 300))
	for y := range 300 {
		for x := range 300 {
			if !matrix.Get(x, y) {
				code.SetGray(x, y, color.Gray{Y: 255})
			}
		}
	}
	op := func(state, result string) answer {
		return ok(fmt.Sprintf(`{"id":"op","state":%q,"result":%s}`, state, result))
	}
	f.on("POST accounts", ok(`{"id":"acc-1"}`))
	f.on("POST accounts/acc-1/auth/login", op("starting", "{}"))
	f.on("GET accounts/acc-1/account-operations/op", op("starting", "{}"),
		op("awaiting_scan", `{"qrAvailable":true,"qrGeneration":1}`), op("awaiting_scan", `{"qrAvailable":true,"qrGeneration":1}`),
		op("awaiting_approval", `{"qrAvailable":true,"qrGeneration":1}`), op("succeeded", "{}"))
	f.on("GET accounts/acc-1/account-operations/op/qr", answer{200, pngOf(code)})
	f.on("GET accounts/acc-1", ok(`{"id":"acc-1","ownUsername":null}`), ok(me))
	f.on("GET accounts/acc-1/profile", ok(`{"username":"wxid_me","alias":"me88","nickname":"Me","avatarRevision":"r1"}`))

	l, err := b.StartLogin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s, err := l.Next(t.Context()); err != nil || s.QR != "http://weixin.qq.com/x/abc" {
		t.Fatalf("first state is %+v: %v", s, err)
	}
	if s, err := l.Next(t.Context()); err != nil || !s.Scanned {
		t.Fatalf("second state is %+v: %v", s, err)
	}
	s, err := l.Next(t.Context())
	if err != nil || s.Account == nil || s.Account.ID != "wxid_me" || s.Account.Nickname != "Me" {
		t.Fatalf("last state is %+v: %v", s, err)
	}
	if _, err = os.Stat(b.marker("acc-1")); !os.IsNotExist(err) {
		t.Error("a finished login is still marked as unfinished")
	}

	// With a client handed out, giving up must leave the session alone.
	if _, err = b.Open("wxid_me"); err != nil {
		t.Fatal(err)
	}
	l.Cancel()
	time.Sleep(200 * time.Millisecond)
	if f.called("logout") {
		t.Error("cancelling signed out a login in use")
	}
}

func TestCancelAfterApproval(t *testing.T) {
	f, b := newFake(t)
	f.on("POST accounts", ok(`{"id":"acc-1"}`))
	f.on("POST accounts/acc-1/auth/login", ok(`{"id":"op","state":"starting"}`))
	f.on("GET accounts/acc-1", ok(me))
	f.on("POST accounts/acc-1/logout", ok(`{"id":"out","state":"succeeded"}`))
	f.on("DELETE accounts/acc-1", ok(`{}`))
	files := filepath.Join(b.dataDir, "accounts", "acc-1")
	if err := os.MkdirAll(files, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := b.StartLogin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	l.Cancel()
	l.Cancel()
	eventually(t, "the login to be removed", func() bool {
		_, err := os.Stat(files)
		return os.IsNotExist(err)
	})
	if !f.called("POST accounts/acc-1/logout") {
		t.Error("the approved session wasn't signed out")
	}
	if _, err = l.Next(t.Context()); !errors.Is(err, wechat.ErrLoginExpired) {
		t.Errorf("a cancelled login says %v", err)
	}
}

func online(t *testing.T) (*fakeDaemon, *client) {
	f, b := newFake(t)
	f.on("GET accounts", ok(`{"items":[`+me+`]}`))
	f.on("GET accounts/acc-1", ok(me))
	f.on("GET accounts/acc-1/events", ok(`{"items":[],"nextCursor":"7"}`))
	c, _ := b.Open("wxid_me")
	return f, c.(*client)
}

func TestEvents(t *testing.T) {
	f, c := online(t)
	a := "GET accounts/acc-1/"
	f.on(a+"messages/m1", ok(`{"id":"m1","serverId":"100","threadId":"wxid_a","senderId":"wxid_a","direction":"incoming","type":1,"body":"hi","createdAt":"2026-12-23T01:02:03+00:00","mentions":{"state":"unknown","self":null,"all":null},"quote":null}`))
	f.on(a+"messages/m2", ok(`{"id":"m2","serverId":"101","threadId":"wxid_a","direction":"incoming","type":49,"appMessageType":74,"createdAt":"2026-12-23T01:02:03Z"}`),
		ok(`{"id":"m2","serverId":"101","threadId":"wxid_a","senderId":"wxid_a","type":49,"appMessageType":6,"body":"a.pdf","createdAt":"2026-12-23T01:02:03Z"}`))
	f.on(a+"threads/wxid_a", ok(`{"id":"wxid_a","unreadCount":0,"readStateVersion":"v","lastMessage":{"createdAt":"2026-12-23T01:02:03Z"}}`))
	events := make(chan wechat.Event, 16)
	c.Connect(t.Context(), func(e wechat.Event) { events <- e })
	next := func() wechat.Event {
		t.Helper()
		select {
		case e := <-events:
			return e
		case <-time.After(20 * time.Second):
			t.Fatal("no event came")
			return nil
		}
	}
	send := func(cursor int, kind, data string) {
		f.events <- fmt.Sprintf("id: %d\ndata: {\"cursor\":\"%d\",\"kind\":%q,\"data\":%s}", cursor, cursor, kind, data)
	}
	if e, isConn := next().(*wechat.ConnectionEvent); !isConn || e.Err != nil {
		t.Fatalf("first event is %+v", e)
	}
	send(8, "message.committed", `{"messageId":"m1"}`)
	if m, isMsg := next().(*wechat.Message); !isMsg || m.ID != "100" || m.Text != "hi" || m.SenderID != "wxid_a" || m.Ref != "m1" {
		t.Fatalf("message is %+v", m)
	}
	send(9, "message.committed", `{"messageId":"m2"}`)
	send(10, "message.updated", `{"messageId":"m2","change":"file_upload_completed"}`)
	if m, isMsg := next().(*wechat.Message); !isMsg || m.ID != "101" || m.Kind != wechat.KindFile {
		t.Fatalf("file is %+v", m)
	}
	f.events <- "id: 11\ndata: {broken"
	send(12, "message.committed", `{"messageId":"deleted"}`)
	send(13, "message.recalled", `{"messageId":"m1","threadId":"wxid_a","serverId":"100","observedAt":"2026-12-23T01:03:00Z"}`)
	if r, isRecall := next().(*wechat.RecallEvent); !isRecall || r.MessageID != "100" || r.SenderID != "wxid_a" || r.Time.IsZero() {
		t.Fatalf("recall is %+v", r)
	}
	f.on(a+"messages/odd", ok(`{"id":7}`))
	f.on("GET status", ok(`{}`))
	send(14, "message.committed", `{"messageId":"odd"}`)
	send(15, "thread.read-state", `{"threadId":"wxid_a"}`)
	if r, isRead := next().(*wechat.ReadEvent); !isRead || r.ChatID != "wxid_a" {
		t.Fatalf("read is %+v", r)
	}
	eventually(t, "the place to be saved", func() bool {
		data, _ := os.ReadFile(c.cursorFile("acc-1"))
		return string(data) == "15"
	})
	f.on("GET accounts/acc-1", ok(strings.Replace(me, "online", "reconnecting", 1)))
	send(16, "account.connection", `{}`)
	if e, isConn := next().(*wechat.ConnectionEvent); !isConn || e.Err == nil || errors.Is(e.Err, wechat.ErrLoggedOut) {
		t.Fatalf("a dropped connection gave %+v", e)
	}
	c.Disconnect()
	c.Disconnect()
}

func TestSignedOut(t *testing.T) {
	f, c := online(t)
	c.grace = 0
	f.on("GET accounts/acc-1", ok(`{"id":"acc-1","authenticated":false,"connection":"disconnected","ownUsername":"wxid_me"}`))
	events := make(chan wechat.Event, 1)
	c.Connect(t.Context(), func(e wechat.Event) { events <- e })
	defer c.Disconnect()
	if e := (<-events).(*wechat.ConnectionEvent); !errors.Is(e.Err, wechat.ErrLoggedOut) {
		t.Fatalf("got %v", e.Err)
	}
}

func TestLogout(t *testing.T) {
	f, c := online(t)
	f.on("POST accounts/acc-1/logout", ok(`{"id":"out","state":"failed"}`), ok(`{"id":"out","state":"needs_login"}`))
	f.on("DELETE accounts/acc-1", ok(`{}`))
	if err := c.Logout(t.Context()); err == nil || f.called("DELETE") {
		t.Fatalf("a failed logout gave %v", err)
	}
	if _, err := os.Stat(c.backend.marker("acc-1")); err != nil {
		t.Error("a session that is still open won't be cleaned up")
	}
	if err := c.Logout(t.Context()); err != nil || !f.called("DELETE accounts/acc-1") {
		t.Fatalf("a session WeChat already ended gave %v", err)
	}
}

func TestOlderLoginIsRemoved(t *testing.T) {
	f, c := online(t)
	old := `{"id":"acc-0","authenticated":false,"connection":"disconnected","ownUsername":"wxid_me"}`
	f.on("GET accounts", ok(`{"items":[`+old+`,`+me+`]}`))
	f.on("DELETE accounts/acc-0", ok(`{}`))
	c.Connect(t.Context(), func(wechat.Event) {})
	defer c.Disconnect()
	eventually(t, "the old login to go", func() bool { return f.called("DELETE accounts/acc-0") })
	if f.called("DELETE accounts/acc-1") {
		t.Error("the current login was removed")
	}
}

func TestSend(t *testing.T) {
	accepted := ok(`{"id":"s","state":"accepted","serverId":"200","localMessageId":"m9"}`)
	for name, test := range map[string]struct {
		submit, status, lookup []answer
		wantID                 string
		uncertain              bool
	}{
		"accepted":        {submit: []answer{ok(`{"id":"s","state":"queued"}`)}, status: []answer{accepted}, wantID: "200"},
		"refused":         {submit: []answer{fail(409, "auth_required")}},
		"rejected":        {submit: []answer{ok(`{"id":"s","state":"queued"}`)}, status: []answer{ok(`{"id":"s","state":"failed","errorCode":"blocked"}`)}},
		"unknown outcome": {submit: []answer{ok(`{"id":"s","state":"needs_review"}`)}, uncertain: true},
		"answer lost":     {submit: []answer{fail(500, "oops")}, lookup: []answer{accepted}, wantID: "200"},
		"no ID yet":       {submit: []answer{ok(`{"id":"s","state":"accepted"}`)}, status: []answer{accepted}, wantID: "200"},
		"never arrived":   {submit: []answer{fail(500, "oops")}},
		"status lost":     {submit: []answer{ok(`{"id":"s","state":"queued"}`)}, status: []answer{fail(404, "not_found")}, uncertain: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, c := online(t)
			f.on("POST accounts/acc-1/sends", test.submit...)
			f.on("GET accounts/acc-1/sends/s", test.status...)
			f.on("GET accounts/acc-1/sends/by-idempotency-key", test.lookup...)
			f.on("GET accounts/acc-1/messages/m9", ok(`{"id":"m9","serverId":"200","createdAt":"2026-12-23T01:02:03Z"}`))
			sent, err := c.SendText(t.Context(), "wxid_a", wechat.OutgoingText{Text: "hi"})
			if test.wantID != "" {
				if err != nil || sent.ID != test.wantID || sent.Time.Year() != 2026 {
					t.Fatalf("got %+v, %v", sent, err)
				}
			} else if err == nil || errors.Is(err, wechat.ErrUncertain) != test.uncertain {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestSendMedia(t *testing.T) {
	f, c := online(t)
	f.on("POST accounts/acc-1/uploads", ok(`{"id":"up"}`))
	f.on("POST accounts/acc-1/sends", ok(`{"id":"job","state":"queued"}`))
	f.on("GET accounts/acc-1/threads/wxid_a/messages", ok(`{"items":[{"id":"m1","serverId":"100"}],"nextCursor":null}`))
	f.on("GET accounts/acc-1/media-jobs/job", ok(`{"id":"job","state":"running"}`), ok(`{"id":"job","state":"accepted","serverMessageId":"300","result":{"messageIds":["m3"]}}`))
	msg := outgoingPNG
	msg.ReplyTo = "100"
	sent, err := c.SendMedia(t.Context(), "wxid_a", msg)
	if err != nil || sent.ID != "300" || !sent.Quoted {
		t.Fatalf("got %+v, %v", sent, err)
	}
	if !f.called(`"kind":"image","quote":{"messageId":"m1","serverId":"100"},"sourceId":"up"`) {
		t.Errorf("the calls were %q", f.calls)
	}
	if !f.called("DELETE accounts/acc-1/uploads/up") {
		t.Error("the upload was left behind")
	}
	long := wechat.OutgoingMedia{Kind: wechat.KindVoice, MIME: "audio/ogg", Duration: 2 * time.Minute}
	if kind := mediaKind(&long); kind != wechat.KindFile {
		t.Errorf("a long voice message goes as %s", kind)
	}
}

func TestDownload(t *testing.T) {
	f, c := online(t)
	a := "GET accounts/acc-1/"
	msg := &wechat.Message{ID: "100", ChatID: "wxid_a", Kind: wechat.KindImage, Ref: "m1"}
	thumb := `{"id":"t","state":"available","variant":"thumbnail"}`
	f.on(a+"messages/m1/media", ok(`{"items":[`+thumb+`,{"id":"o","state":"pending","variant":"original"}]}`))
	f.on("POST accounts/acc-1/messages/m1/media-transfers", ok(`{"id":"j","state":"queued"}`))
	f.on(a+"media-jobs/j", ok(`{"id":"j","state":"available","assetId":"o"}`))
	f.on(a+"media/o", ok(`{"id":"o","state":"available","variant":"original","contentType":"image/png"}`))
	f.on(a+"media/o/content", answer{200, outgoingPNG.Data})
	file, err := c.Download(t.Context(), msg)
	if err != nil || file.MIME != "image/png" || file.Width != 40 || file.Height != 30 {
		t.Fatalf("got %+v, %v", file, err)
	}
	f.on(a+"media-jobs/j", ok(`{"id":"j","state":"expired"}`))
	f.on(a+"messages/m2/media", ok(`{"items":[{"id":"o","state":"available","variant":"standard"},{"id":"x","state":"pending","variant":"original"}]}`))
	f.on("POST accounts/acc-1/messages/m2/media-transfers", ok(`{"id":"j","state":"queued"}`))
	if _, err = c.Download(t.Context(), &wechat.Message{ID: "101", Kind: wechat.KindImage, Ref: "m2"}); err != nil {
		t.Fatalf("the copy that was there wasn't used: %v", err)
	}
	if _, err = c.Download(t.Context(), msg); !errors.Is(err, wechat.ErrMediaGone) {
		t.Fatalf("an expired file gave %v", err)
	}
}

func TestHistoryAndPeople(t *testing.T) {
	f, c := online(t)
	a := "GET accounts/acc-1/"
	line := func(id string, minute int, extra string) string {
		return fmt.Sprintf(`{"id":"l%s","serverId":%q,"threadId":"1@chatroom","type":1,"body":"b%s","createdAt":"2026-12-23T01:%02d:00Z"%s}`, id, id, id, minute, extra)
	}
	f.on(a+"threads/1@chatroom/messages",
		ok(`{"items":[`+line("5", 5, "")+`,`+line("4", 4, `,"recall":{"observedAt":"x"}`)+`,{"id":"x","deleted":true}],"nextCursor":"n"}`),
		ok(`{"items":[`+line("3", 3, `,"direction":"outgoing"`)+`,`+line("2", 2, "")+`],"nextCursor":null}`))
	since := time.Date(2026, 12, 23, 1, 3, 0, 0, time.UTC)
	got, err := c.History(t.Context(), "1@chatroom", since, 50)
	if err != nil || len(got) != 2 || got[0].ID != "3" || got[1].ID != "5" {
		t.Fatalf("history is %+v, %v", got, err)
	}
	if got[0].SenderID != "wxid_me" || got[1].SenderID != wechat.TeamID {
		t.Errorf("senders are %s and %s", got[0].SenderID, got[1].SenderID)
	}

	f.on(a+"groups/1@chatroom", ok(`{"id":"1@chatroom","displayName":null,"name":"","ownerId":"wxid_b"}`))
	f.on(a+"groups/1@chatroom/members", ok(`{"items":[{"username":"wxid_me"},{"username":"wxid_b","nickname":"Bob","remark":"secret","roomDisplayName":null},{"username":"wxid_c","nickname":"Cat","roomDisplayName":"C"}],"nextCursor":null}`))
	group, err := c.Group(t.Context(), "1@chatroom")
	if err != nil || group.Name != "Bob, C" || len(group.Members) != 3 || group.OwnerID != "wxid_b" {
		t.Fatalf("group is %+v, %v", group, err)
	}
	f.on(a+"avatars/wxid_c", fail(404, "not_found"), answer{200, outgoingPNG.Data})
	f.on("POST accounts/acc-1/avatars/wxid_c/refresh", ok(`{}`))
	cat, err := c.Contact(t.Context(), "wxid_c")
	if err != nil || cat.Nickname != "Cat" || cat.Avatar != "wxid_c#v1" {
		t.Fatalf("a group member is %+v, %v", cat, err)
	}
	if data, err := c.Avatar(t.Context(), cat.Avatar); err != nil || len(data) == 0 {
		t.Errorf("their picture: %v", err)
	}
}

func TestMarkRead(t *testing.T) {
	f, c := online(t)
	f.on("GET accounts/acc-1/threads/wxid_a", ok(`{"id":"wxid_a","unreadCount":2,"readStateVersion":"v1","lastMessage":{"createdAt":"2026-12-23T01:02:03Z"}}`))
	f.on("POST accounts/acc-1/threads/wxid_a/read-state", fail(409, "version_conflict"), ok(`{}`))
	at := time.Date(2026, 12, 23, 1, 2, 3, 0, time.UTC)
	if err := c.MarkRead(t.Context(), "wxid_a", at.Add(-time.Minute)); err != nil || f.called("read-state") {
		t.Errorf("a newer message was marked read too: %v", err)
	}
	if err := c.MarkRead(t.Context(), "wxid_a", at); err != nil || !f.called(`{"expectedVersion":"v1"}`) {
		t.Errorf("not marked: %v", err)
	}
}
