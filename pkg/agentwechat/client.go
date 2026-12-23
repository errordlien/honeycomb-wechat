package agentwechat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

const (
	// checkInterval is how often the connection is looked at, on top of when
	// the daemon says it changed.
	checkInterval = 20 * time.Second
	// signedOutGrace is how long an account must look signed out before the
	// person is told to log in again. The daemon renews sessions by itself,
	// and needs a moment to load them after a start.
	signedOutGrace = time.Minute
	reconnectPause = 5 * time.Second
	// maxEventTries is how often an event is tried before it's skipped, so one
	// broken message can't hold up the rest.
	maxEventTries = 5

	maxAvatar = 16 << 20
)

// client is one WeChat account.
type client struct {
	backend *Backend
	api     *api
	log     zerolog.Logger
	// id is the account's WeChat ID.
	id string

	grace time.Duration

	mu      sync.Mutex
	account string
	cancel  context.CancelFunc
	done    chan struct{}
	// members remembers people who are only known from a group.
	members map[string]*wechat.Contact
}

var _ wechat.Client = (*client)(nil)

func newClient(b *Backend, id string) *client {
	return &client{
		backend: b,
		api:     b.api,
		log:     b.log.With().Str("wechat_id", id).Logger(),
		id:      id,
		grace:   signedOutGrace,
		members: make(map[string]*wechat.Contact),
	}
}

func (c *client) Connect(ctx context.Context, handler func(wechat.Event)) {
	c.Disconnect()
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	c.mu.Lock()
	c.cancel, c.done = cancel, done
	c.mu.Unlock()
	go func() {
		defer close(done)
		s := &session{client: c, handler: handler}
		s.run(ctx)
	}()
}

func (c *client) Disconnect() {
	c.mu.Lock()
	cancel, done := c.cancel, c.done
	c.cancel, c.done = nil, nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// resolve finds the daemon's ID for this account.
func (c *client) resolve(ctx context.Context) (string, error) {
	c.mu.Lock()
	account := c.account
	c.mu.Unlock()
	if account != "" {
		return account, nil
	}
	info, _, err := c.backend.find(ctx, c.id)
	if err != nil {
		return "", err
	} else if info == nil {
		return "", wechat.ErrLoggedOut
	}
	c.setAccount(info.ID)
	return info.ID, nil
}

func (c *client) setAccount(account string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.account = account
}

// path is a path within this account.
func (c *client) path(ctx context.Context, segments ...string) (string, error) {
	account, err := c.resolve(ctx)
	if err != nil {
		return "", err
	}
	return path(append([]string{"accounts", account}, segments...)...), nil
}

func (c *client) get(ctx context.Context, into any, query url.Values, segments ...string) error {
	p, err := c.path(ctx, segments...)
	if err != nil {
		return err
	}
	return c.api.get(ctx, p, query, into)
}

func (c *client) post(ctx context.Context, into any, key string, body any, segments ...string) error {
	p, err := c.path(ctx, segments...)
	if err != nil {
		return err
	}
	return c.api.post(ctx, p, key, body, into)
}

func (c *client) Logout(ctx context.Context) error {
	account, err := c.resolve(ctx)
	if errors.Is(err, wechat.ErrLoggedOut) {
		return nil
	} else if err != nil {
		return err
	}
	c.Disconnect()
	if err = c.backend.signOut(ctx, account); err != nil {
		// Nobody can ask again once the login is gone, so the next start does.
		return errors.Join(err, c.backend.mark(account))
	}
	c.backend.remove(ctx, account)
	c.setAccount("")
	c.backend.mu.Lock()
	delete(c.backend.opened, c.id)
	c.backend.mu.Unlock()
	_ = os.Remove(c.cursorFile(account))
	return nil
}

// session is one Connect. Everything in it runs in one goroutine, apart from
// reading the event stream.
type session struct {
	*client
	handler func(wechat.Event)

	account string
	cursor  string
	// reported is the state last told to the handler: nil before the first.
	reported       *string
	signedOutSince time.Time
	connectAsked   time.Time
	// cleaned is true once older logins of the account have been dealt with.
	cleaned bool
}

func (s *session) run(ctx context.Context) {
	for ctx.Err() == nil {
		err := s.follow(ctx)
		if ctx.Err() != nil {
			return
		}
		if hasCode(err, "event_cursor_expired") {
			// Too long away. The bridge catches up from history on connecting.
			s.log.Warn().Msg("WeChat's event log doesn't go back far enough")
			s.setCursor("")
			s.reported = nil
			continue
		}
		s.log.Debug().Err(err).Msg("Lost agent-wechat's event stream")
		// The stream can end without WeChat being gone.
		if err = s.check(ctx); err != nil && ctx.Err() == nil {
			s.report(err)
		}
		_ = wait(ctx, reconnectPause)
	}
}

// report tells the bridge about a change in the connection.
func (s *session) report(err error) {
	state := ""
	if err != nil {
		state = err.Error()
	}
	if s.reported != nil && *s.reported == state {
		return
	}
	s.reported = &state
	s.handler(&wechat.ConnectionEvent{Err: err})
}

// follow finds the account and passes on its events until something breaks.
func (s *session) follow(ctx context.Context) error {
	info, others, err := s.backend.find(ctx, s.id)
	if err != nil {
		return err
	} else if info == nil {
		return s.missing()
	}
	if s.account != info.ID {
		s.account = info.ID
		s.setAccount(info.ID)
		s.loadCursor()
	}
	if info.Authenticated && len(others) > 0 && !s.cleaned {
		s.cleaned = true
		go func() {
			for _, old := range others {
				s.log.Info().Str("account", old.ID).Msg("Removing an older login of the same WeChat account")
				s.backend.discard(old.ID)
			}
		}()
	}
	if s.cursor == "" {
		cursor, err := s.api.newestCursor(ctx, s.account)
		if err != nil {
			return err
		}
		s.setCursor(cursor)
	}
	if err = s.check(ctx); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	events := make(chan *event)
	ended := make(chan error, 1)
	go func() {
		ended <- s.api.stream(ctx, s.account, s.cursorNow(), func(evt *event) error {
			select {
			case events <- evt:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		close(ended)
	}()
	defer func() {
		cancel()
		<-ended
	}()
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	for {
		select {
		case evt := <-events:
			if err = s.handle(ctx, evt); err != nil {
				return err
			}
			s.setCursor(evt.Cursor)
		case <-ticker.C:
			if err = s.check(ctx); err != nil {
				return err
			}
		case err = <-ended:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *session) missing() error {
	if s.signedOutSince.IsZero() {
		s.signedOutSince = time.Now()
	}
	if time.Since(s.signedOutSince) >= s.grace {
		return wechat.ErrLoggedOut
	}
	return errors.New("waiting for WeChat to load this account")
}

// check asks the daemon how the connection is and reports changes. It only
// fails when the daemon itself doesn't answer.
func (s *session) check(ctx context.Context) error {
	if s.account == "" {
		return s.missing()
	}
	var info accountInfo
	err := s.api.get(ctx, path("accounts", s.account), nil, &info)
	if isStatus(err, http.StatusNotFound) {
		s.account = ""
		s.setAccount("")
		return s.missing()
	} else if err != nil {
		return err
	}
	switch {
	case info.Authenticated && isConnected(info.Connection):
		s.signedOutSince = time.Time{}
		s.report(nil)
	case !info.Authenticated && !isConnecting(info.Connection):
		s.report(s.missing())
	default:
		s.signedOutSince = time.Time{}
		s.report(fmt.Errorf("WeChat is %s", strings.ReplaceAll(info.Connection, "_", " ")))
		if info.Connection == "disconnected" && time.Since(s.connectAsked) > time.Minute {
			s.connectAsked = time.Now()
			if err = s.api.post(ctx, path("accounts", s.account, "connect"), "", struct{}{}, nil); err != nil {
				s.log.Warn().Err(err).Msg("Failed to ask agent-wechat to connect")
			}
		}
	}
	return nil
}

func isConnected(state string) bool  { return state == "online" || state == "connected" }
func isConnecting(state string) bool { return state == "connecting" || state == "reconnecting" }

// The cursor is saved so that recalls and reads that happen while the bridge
// is off aren't missed.
func (c *client) cursorFile(account string) string {
	return filepath.Join(c.backend.dataDir, "cursors", filepath.Base(account))
}

func (s *session) loadCursor() {
	data, _ := os.ReadFile(s.cursorFile(s.account))
	s.cursor = strings.TrimSpace(string(data))
}

func (s *session) cursorNow() string {
	if s.cursor == "" {
		return "0"
	}
	return s.cursor
}

func (s *session) setCursor(cursor string) {
	s.cursor = cursor
	file := s.cursorFile(s.account)
	err := os.MkdirAll(filepath.Dir(file), 0o700)
	if err == nil {
		err = os.WriteFile(file, []byte(cursor), 0o600)
	}
	if err != nil {
		s.log.Warn().Err(err).Msg("Failed to save the place in WeChat's event log")
	}
}

// handle passes one event on. An error means the daemon can't be reached, and
// the event comes again.
func (s *session) handle(ctx context.Context, evt *event) error {
	for try := 1; ; try++ {
		out, err := s.convertEvent(ctx, evt)
		if err == nil {
			if out != nil && ctx.Err() == nil {
				s.handler(out)
			}
			return nil
		}
		if refused(err) || try == maxEventTries {
			// If the daemon is gone, it's not the event's fault.
			if down := s.api.get(ctx, "/v1/status", nil, nil); down != nil {
				return down
			}
			s.log.Warn().Err(err).Str("kind", evt.Kind).Msg("Skipping a WeChat event")
			return nil
		}
		if err = wait(ctx, time.Duration(try)*pollInterval); err != nil {
			return err
		}
	}
}

// eventData has the fields used from any kind of event.
type eventData struct {
	MessageID  string    `json:"messageId"`
	ServerID   string    `json:"serverId"`
	Change     string    `json:"change"`
	ObservedAt time.Time `json:"observedAt"`
	RecalledAt time.Time `json:"recalledAt"`

	ThreadID  string `json:"threadId"`
	GroupID   string `json:"groupId"`
	RoomID    string `json:"roomId"`
	ContactID string `json:"contactId"`
	Username  string `json:"username"`
	ID        string `json:"id"`
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *session) convertEvent(ctx context.Context, evt *event) (wechat.Event, error) {
	var data eventData
	if err := json.Unmarshal(evt.Data, &data); err != nil {
		s.log.Warn().Err(err).Str("kind", evt.Kind).Msg("Couldn't read a WeChat event")
		return nil, nil
	}
	switch evt.Kind {
	case "message.updated":
		// Other changes are to messages the bridge has already shown.
		if data.Change != "file_upload_completed" && data.Change != "voice_note_finished" {
			return nil, nil
		}
		fallthrough
	case "message.committed":
		msg, err := s.message(ctx, data.MessageID)
		if err != nil || msg == nil {
			return nil, err
		}
		return msg, nil
	case "message.recalled":
		return s.recalled(ctx, &data)
	case "thread.read-state":
		return s.readState(ctx, first(data.ThreadID, data.ID))
	case "group.updated":
		if id := first(data.GroupID, data.RoomID, data.ThreadID, data.ID); wechat.IsGroup(id) {
			return &wechat.GroupEvent{GroupID: id}, nil
		}
	case "contact.updated":
		id := first(data.ContactID, data.Username, data.ID)
		if id == "" || wechat.IsGroup(id) {
			return nil, nil
		}
		contact, err := s.contact(ctx, id, false)
		if err != nil {
			return nil, err
		}
		return &wechat.ContactEvent{Contact: contact}, nil
	case "account.connection", "account.updated":
		return nil, s.check(ctx)
	}
	return nil, nil
}

func (s *session) recalled(ctx context.Context, data *eventData) (wechat.Event, error) {
	out := &wechat.RecallEvent{ChatID: data.ThreadID, MessageID: data.ServerID, Time: data.RecalledAt}
	if out.Time.IsZero() {
		out.Time = data.ObservedAt
	}
	if data.MessageID != "" {
		var msg nativeMessage
		err := s.get(ctx, &msg, nil, "messages", data.MessageID)
		if err != nil && !refused(err) {
			return nil, err
		}
		if out.SenderID = msg.SenderID; msg.Direction == "outgoing" {
			out.SenderID = s.id
		}
	}
	return out, nil
}

type thread struct {
	ID               string `json:"id"`
	ReadStateVersion string `json:"readStateVersion"`
	UnreadCount      *int   `json:"unreadCount"`
	LastMessage      *struct {
		CreatedAt time.Time `json:"createdAt"`
	} `json:"lastMessage"`
}

func (s *session) readState(ctx context.Context, chatID string) (wechat.Event, error) {
	if chatID == "" {
		return nil, nil
	}
	var t thread
	if err := s.get(ctx, &t, nil, "threads", chatID); err != nil {
		return nil, err
	}
	if t.UnreadCount == nil || *t.UnreadCount > 0 || t.LastMessage == nil || t.LastMessage.CreatedAt.IsZero() {
		return nil, nil
	}
	return &wechat.ReadEvent{ChatID: chatID, UpTo: t.LastMessage.CreatedAt}, nil
}

func (c *client) MarkRead(ctx context.Context, chatID string, upTo time.Time) error {
	for try := 1; ; try++ {
		var t thread
		if err := c.get(ctx, &t, nil, "threads", chatID); err != nil {
			return err
		}
		if t.UnreadCount != nil && *t.UnreadCount == 0 {
			return nil
		}
		// WeChat can only mark the whole chat, and its times are whole seconds.
		if t.LastMessage != nil && t.LastMessage.CreatedAt.Truncate(time.Second).After(upTo) {
			return nil
		}
		err := c.post(ctx, nil, "", map[string]string{"expectedVersion": t.ReadStateVersion}, "threads", chatID, "read-state")
		// A conflict means something arrived in between.
		if err == nil || !isStatus(err, http.StatusConflict) || try == 3 {
			return err
		}
	}
}

func (c *client) Typing(ctx context.Context, chatID string, typing bool) error {
	if wechat.IsGroup(chatID) || wechat.IsOfficialAccount(chatID) {
		return nil
	}
	p, err := c.path(ctx, "threads", chatID, "typing")
	if err != nil {
		return err
	}
	return c.api.call(ctx, request{method: http.MethodPut, path: p, body: map[string]bool{"active": typing}}, nil)
}

func (c *client) Chats(ctx context.Context) ([]wechat.Chat, error) {
	p, err := c.path(ctx, "threads")
	if err != nil {
		return nil, err
	}
	var out []wechat.Chat
	err = each(ctx, c.api, p, nil, func(t *thread) bool {
		if t.LastMessage != nil {
			out = append(out, wechat.Chat{ID: t.ID, LastMessage: t.LastMessage.CreatedAt})
		}
		return true
	})
	return out, err
}

type nativeContact struct {
	Username string `json:"username"`
	Alias    string `json:"alias"`
	Nickname string `json:"nickname"`
	Remark   string `json:"remark"`
}

func (n *nativeContact) contact() *wechat.Contact {
	return &wechat.Contact{ID: n.Username, Alias: n.Alias, Nickname: n.Nickname, Remark: n.Remark}
}

func (c *client) Contact(ctx context.Context, id string) (*wechat.Contact, error) {
	return c.contact(ctx, id, true)
}

// contact looks someone up. fetch also gets a picture the daemon doesn't have
// yet.
func (c *client) contact(ctx context.Context, id string, fetch bool) (*wechat.Contact, error) {
	if id == c.id {
		account, err := c.resolve(ctx)
		if err != nil {
			return nil, err
		}
		return c.backend.self(ctx, account)
	}
	var n nativeContact
	err := c.get(ctx, &n, nil, "contacts", id)
	contact := n.contact()
	if isStatus(err, http.StatusNotFound) || (err == nil && n.Nickname == "" && n.Username != "") {
		// Strangers in a group aren't in the contact list.
		c.mu.Lock()
		member := c.members[id]
		c.mu.Unlock()
		switch {
		case member != nil:
			known := *member
			known.Remark = n.Remark
			contact = &known
		case id == wechat.TeamID:
			contact = &wechat.Contact{ID: id, Nickname: "WeChat"}
		case err != nil:
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	contact.ID = id
	contact.Avatar = c.avatarRef(ctx, id, fetch)
	return contact, nil
}

func (c *client) Contacts(ctx context.Context) ([]*wechat.Contact, error) {
	p, err := c.path(ctx, "contacts")
	if err != nil {
		return nil, err
	}
	var out []*wechat.Contact
	err = each(ctx, c.api, p, url.Values{"relation": {"friend"}}, func(n *nativeContact) bool {
		// Pictures are left out: asking for each would take too long.
		out = append(out, n.contact())
		return true
	})
	return out, err
}

func (c *client) Group(ctx context.Context, id string) (*wechat.Group, error) {
	var g struct {
		DisplayName string `json:"displayName"`
		Name        string `json:"name"`
		OwnerID     string `json:"ownerId"`
	}
	if err := c.get(ctx, &g, nil, "groups", id); err != nil {
		return nil, err
	}
	out := &wechat.Group{ID: id, Name: first(g.DisplayName, g.Name), OwnerID: g.OwnerID}
	p, err := c.path(ctx, "groups", id, "members")
	if err != nil {
		return nil, err
	}
	type member struct {
		nativeContact
		RoomDisplayName string `json:"roomDisplayName"`
	}
	var names []string
	known := make(map[string]*wechat.Contact)
	err = each(ctx, c.api, p, nil, func(m *member) bool {
		out.Members = append(out.Members, wechat.GroupMember{ID: m.Username, Nickname: m.RoomDisplayName})
		contact := m.contact()
		contact.Remark = ""
		known[m.Username] = contact
		if m.Username != c.id && len(names) < 3 {
			names = append(names, first(m.RoomDisplayName, contact.PublicName()))
		}
		return true
	})
	c.mu.Lock()
	for username, contact := range known {
		c.members[username] = contact
	}
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// Like WeChat, call a group without a name after who is in it.
	if out.Name == "" || out.Name == id {
		out.Name = strings.Join(names, ", ")
	}
	return out, nil
}

// A picture is named by who it belongs to and its version. The account's own
// is kept apart by the daemon.
const selfAvatar = "self#"

// avatarRef returns "" when there is no picture, or none can be had now.
func (c *client) avatarRef(ctx context.Context, id string, fetch bool) string {
	p, err := c.path(ctx, "avatars", id)
	if err != nil {
		return ""
	}
	tag := func() (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		resp, err := c.api.do(ctx, request{method: http.MethodGet, path: p})
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		return strings.Trim(strings.TrimPrefix(resp.Header.Get("ETag"), "W/"), `"`), nil
	}
	etag, err := tag()
	if isStatus(err, http.StatusNotFound) && fetch {
		if err = c.api.post(ctx, p+"/refresh", "", struct{}{}, nil); err == nil {
			etag, err = tag()
		}
	}
	if err != nil {
		if !isStatus(err, http.StatusNotFound) {
			c.log.Debug().Err(err).Str("contact_id", id).Msg("No picture for a WeChat contact")
		}
		return ""
	}
	return id + "#" + etag
}

func (c *client) Avatar(ctx context.Context, ref string) ([]byte, error) {
	segments := []string{"profile", "avatar"}
	if !strings.HasPrefix(ref, selfAvatar) {
		id, _, _ := strings.Cut(ref, "#")
		segments = []string{"avatars", id}
	}
	p, err := c.path(ctx, segments...)
	if err != nil {
		return nil, err
	}
	data, _, err := c.api.bytes(ctx, p, nil, maxAvatar)
	return data, err
}

func (c *client) Recall(ctx context.Context, chatID, messageID string) error {
	ref, err := c.findRef(ctx, chatID, messageID)
	if err != nil {
		return err
	}
	var op operation
	if err = c.post(ctx, &op, uuid.NewString(), map[string]string{"serverId": messageID}, "messages", ref, "recall"); err != nil {
		return err
	}
	account, err := c.resolve(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return c.backend.finish(ctx, account, &op)
}
