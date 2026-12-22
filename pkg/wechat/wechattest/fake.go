// Package wechattest is a stand-in for WeChat that tests can script.
package wechattest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

// Fake is a Backend and the Client of its only account.
type Fake struct {
	Self *wechat.Contact
	// States feeds the login in progress.
	States chan wechat.LoginState
	// Calls gets a line for everything the bridge asks for that changes
	// something.
	Calls chan string

	mu       sync.Mutex
	handler  func(wechat.Event)
	contacts map[string]*wechat.Contact
	groups   map[string]*wechat.Group
	files    map[string]*wechat.File
	history  []*wechat.Message
	nextID   int
	sendErr  error
}

func New(self *wechat.Contact) *Fake {
	return &Fake{
		Self:     self,
		States:   make(chan wechat.LoginState, 8),
		Calls:    make(chan string, 64),
		contacts: map[string]*wechat.Contact{self.ID: self},
		groups:   make(map[string]*wechat.Group),
		files:    make(map[string]*wechat.File),
		nextID:   7000,
	}
}

func (f *Fake) AddContact(c *wechat.Contact) { f.locked(func() { f.contacts[c.ID] = c }) }
func (f *Fake) AddGroup(g *wechat.Group)     { f.locked(func() { f.groups[g.ID] = g }) }
func (f *Fake) AddFile(msgID string, file *wechat.File) {
	f.locked(func() { f.files[msgID] = file })
}
func (f *Fake) AddHistory(m ...*wechat.Message) {
	f.locked(func() { f.history = append(f.history, m...) })
}

// FailSends makes sends fail with err, or work again with nil.
func (f *Fake) FailSends(err error) { f.locked(func() { f.sendErr = err }) }

func (f *Fake) locked(do func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	do()
}

// Emit delivers an event as if WeChat had sent it.
func (f *Fake) Emit(evt wechat.Event) {
	f.mu.Lock()
	handler := f.handler
	f.mu.Unlock()
	if handler == nil {
		panic("wechattest: Emit before Connect")
	}
	handler(evt)
}

type login struct {
	f      *Fake
	cancel context.CancelFunc
	ctx    context.Context
}

func (f *Fake) StartLogin(context.Context) (wechat.Login, error) {
	ctx, cancel := context.WithCancel(context.Background())
	return &login{f: f, ctx: ctx, cancel: cancel}, nil
}

func (l *login) Next(ctx context.Context) (wechat.LoginState, error) {
	select {
	case state := <-l.f.States:
		return state, nil
	case <-l.ctx.Done():
		return wechat.LoginState{}, wechat.ErrLoginExpired
	case <-ctx.Done():
		return wechat.LoginState{}, ctx.Err()
	}
}

func (l *login) Cancel() { l.cancel() }

func (f *Fake) Open(accountID string) (wechat.Client, error) {
	if accountID != f.Self.ID {
		return nil, fmt.Errorf("unknown account %q", accountID)
	}
	return f, nil
}

func (f *Fake) Connect(_ context.Context, handler func(wechat.Event)) error {
	f.locked(func() { f.handler = handler })
	handler(&wechat.ConnectionEvent{})
	return nil
}

func (f *Fake) Disconnect() { f.locked(func() { f.handler = nil }) }

func (f *Fake) Logout(context.Context) error {
	f.Calls <- "logout"
	return nil
}

func (f *Fake) Contact(_ context.Context, id string) (*wechat.Contact, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.contacts[id]; c != nil {
		return c, nil
	}
	return nil, errors.New("no such contact")
}

func (f *Fake) Contacts(context.Context) ([]*wechat.Contact, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*wechat.Contact
	for _, c := range f.contacts {
		if c != f.Self {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *Fake) Group(_ context.Context, id string) (*wechat.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if g := f.groups[id]; g != nil {
		return g, nil
	}
	return nil, errors.New("no such group")
}

func (f *Fake) Avatar(context.Context, string) ([]byte, error) {
	return nil, errors.New("no avatar")
}

func (f *Fake) send(call string) (*wechat.Sent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls <- call
	if f.sendErr != nil {
		return nil, f.sendErr
	}
	f.nextID++
	return &wechat.Sent{ID: fmt.Sprint(f.nextID), Time: time.Now()}, nil
}

func (f *Fake) SendText(_ context.Context, chatID string, msg wechat.OutgoingText) (*wechat.Sent, error) {
	return f.send(fmt.Sprintf("text %s %q reply=%s", chatID, msg.Text, msg.ReplyTo))
}

func (f *Fake) SendMedia(_ context.Context, chatID string, msg wechat.OutgoingMedia) (*wechat.Sent, error) {
	return f.send(fmt.Sprintf("%s %s %s %d bytes", msg.Kind, chatID, msg.FileName, len(msg.Data)))
}

func (f *Fake) Recall(_ context.Context, chatID, messageID string) error {
	f.Calls <- fmt.Sprintf("recall %s %s", chatID, messageID)
	return nil
}

func (f *Fake) MarkRead(_ context.Context, chatID string, _ time.Time) error {
	f.Calls <- "read " + chatID
	return nil
}

func (f *Fake) Download(_ context.Context, msg *wechat.Message) (*wechat.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if file := f.files[msg.ID]; file != nil {
		return file, nil
	}
	return nil, wechat.ErrMediaGone
}

func (f *Fake) History(_ context.Context, chatID string, after time.Time, limit int) ([]*wechat.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*wechat.Message
	for _, m := range f.history {
		if m.ChatID == chatID && m.Time.After(after) {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b *wechat.Message) int { return a.Time.Compare(b.Time) })
	return out[max(0, len(out)-limit):], nil
}
