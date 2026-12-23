// Package agentwechat reaches WeChat through agent-wechat, a program that
// logs in as a WeChat for Linux computer would. The bridge starts it and talks
// to its HTTP API: https://thisnick.github.io/agent-wechat/
package agentwechat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
	"github.com/rs/zerolog"

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

const (
	// loginTimeout covers finding the phone, scanning and approving.
	loginTimeout = 5 * time.Minute
	pollInterval = 500 * time.Millisecond
	// signOutTimeout bounds ending a session nobody is waiting for.
	signOutTimeout = time.Minute
)

// Backend holds the WeChat accounts of one agent-wechat daemon.
//
// The daemon has its own account IDs, one for each login. The bridge only
// knows WeChat's IDs, so a login is found by who it belongs to.
type Backend struct {
	api     *api
	log     zerolog.Logger
	dataDir string
	daemon  *daemon

	mu sync.Mutex
	// opened has the WeChat IDs that Open handed out a client for.
	opened map[string]bool
	// newest is the daemon's account for the latest login of a WeChat ID.
	newest map[string]string
}

var _ wechat.Backend = (*Backend)(nil)

func newBackend(a *api, log zerolog.Logger, dataDir string) *Backend {
	return &Backend{api: a, log: log, dataDir: dataDir, opened: make(map[string]bool), newest: make(map[string]string)}
}

// Stop ends the daemon. The sessions stay logged in.
func (b *Backend) Stop() {
	if b.daemon != nil {
		b.daemon.stop()
	}
}

// Open returns the client of an account that has logged in before.
func (b *Backend) Open(accountID string) (wechat.Client, error) {
	b.mu.Lock()
	b.opened[accountID] = true
	b.mu.Unlock()
	return newClient(b, accountID), nil
}

func (b *Backend) accounts(ctx context.Context) ([]*accountInfo, error) {
	var page struct {
		Items []*accountInfo `json:"items"`
	}
	err := b.api.get(ctx, path("accounts"), nil, &page)
	return page.Items, err
}

// marker is a file that exists while a login is unfinished. Only what has one
// may be cleared at the next start: a real session must never be taken for a
// leftover because the daemon hasn't loaded it yet.
func (b *Backend) marker(account string) string {
	return filepath.Join(b.dataDir, "unfinished", account)
}

func (b *Backend) mark(account string) error {
	if err := os.MkdirAll(filepath.Dir(b.marker(account)), 0o700); err != nil {
		return err
	}
	return os.WriteFile(b.marker(account), nil, 0o600)
}

func (b *Backend) unmark(account string) error {
	err := os.Remove(b.marker(account))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// removeUnfinished clears logins that were cut off by a restart.
func (b *Backend) removeUnfinished() {
	entries, err := os.ReadDir(filepath.Join(b.dataDir, "unfinished"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		b.awaitSession(entry.Name())
		b.discard(entry.Name())
	}
}

// awaitSession gives the daemon time to load a session after a start. Before
// that, one that's still open looks signed out.
func (b *Backend) awaitSession(account string) {
	ctx, cancel := context.WithTimeout(context.Background(), signedOutGrace)
	defer cancel()
	for {
		var info accountInfo
		err := b.api.get(ctx, path("accounts", account), nil, &info)
		if isStatus(err, http.StatusNotFound) || info.Authenticated || wait(ctx, time.Second) != nil {
			return
		}
	}
}

// discard ends a login nobody will use.
func (b *Backend) discard(account string) {
	ctx, cancel := context.WithTimeout(context.Background(), signOutTimeout)
	defer cancel()
	// The phone may have approved it just before.
	var info accountInfo
	err := b.api.get(ctx, path("accounts", account), nil, &info)
	if err == nil && info.Authenticated {
		err = b.signOut(ctx, account)
	}
	if err != nil && !isStatus(err, http.StatusNotFound) {
		b.log.Err(err).Msg("Failed to end an abandoned WeChat login")
		return
	}
	b.remove(ctx, account)
}

// remove forgets a login that is signed out, with everything saved for it.
func (b *Backend) remove(ctx context.Context, account string) {
	err := b.api.call(ctx, request{
		method: http.MethodDelete, path: path("accounts", account),
		body: map[string]string{"confirmAccountId": account},
	}, nil)
	if err != nil && !isStatus(err, http.StatusNotFound) {
		b.log.Warn().Err(err).Str("account", account).Msg("Failed to remove a WeChat login")
		return
	}
	// The daemon keeps the files, and they hold messages.
	if account != filepath.Base(account) || strings.HasPrefix(account, ".") {
		return
	}
	if err = os.RemoveAll(filepath.Join(b.dataDir, "accounts", account)); err != nil {
		b.log.Warn().Err(err).Str("account", account).Msg("Failed to delete a WeChat login's files")
	}
	if err = b.unmark(account); err != nil {
		b.log.Warn().Err(err).Msg("Failed to forget an unfinished WeChat login")
	}
}

// find returns the daemon's account for a WeChat ID, or nil. If the person
// logged in more than once, others has the older ones.
func (b *Backend) find(ctx context.Context, wechatID string) (current *accountInfo, others []*accountInfo, err error) {
	accounts, err := b.accounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	b.mu.Lock()
	newest := b.newest[wechatID]
	b.mu.Unlock()
	for _, a := range accounts {
		if a.OwnUsername != wechatID {
			continue
		}
		better := current == nil || a.ID == newest || (current.ID != newest && a.Authenticated && !current.Authenticated)
		if !better {
			others = append(others, a)
			continue
		}
		if current != nil {
			others = append(others, current)
		}
		current = a
	}
	return current, others, nil
}

// signOut ends a session on WeChat's side. One that WeChat has already ended
// counts too.
func (b *Backend) signOut(ctx context.Context, account string) error {
	ctx, cancel := context.WithTimeout(ctx, signOutTimeout)
	defer cancel()
	var op operation
	err := b.api.post(ctx, path("accounts", account, "logout"), uuid.NewString(), struct{}{}, &op)
	if err == nil {
		err = b.finish(ctx, account, &op)
	}
	if op.State == "needs_login" || hasCode(err, "auth_required") {
		return nil
	}
	return err
}

// finish waits for an operation to succeed.
func (b *Backend) finish(ctx context.Context, account string, op *operation) error {
	id := op.ID
	for {
		switch op.State {
		case "succeeded":
			return nil
		case "needs_review":
			return fmt.Errorf("%w: %s", wechat.ErrUncertain, op.why())
		case "failed", "cancelled", "expired", "rejected", "needs_login":
			return fmt.Errorf("WeChat refused: %s", op.why())
		}
		if err := wait(ctx, pollInterval); err != nil {
			return err
		}
		*op = operation{}
		if err := b.api.get(ctx, path("accounts", account, "account-operations", id), nil, op); err != nil {
			return err
		}
	}
}

// StartLogin makes a new login on the daemon and asks WeChat for a QR code.
func (b *Backend) StartLogin(ctx context.Context) (wechat.Login, error) {
	var account accountInfo
	if err := b.api.post(ctx, path("accounts"), "", struct{}{}, &account); err != nil {
		return nil, err
	}
	if err := b.mark(account.ID); err != nil {
		b.remove(ctx, account.ID)
		return nil, err
	}
	l := &login{backend: b, account: account.ID}
	l.ctx, l.stop = context.WithTimeout(context.WithoutCancel(ctx), loginTimeout+time.Minute)
	var op operation
	err := b.api.post(ctx, path("accounts", account.ID, "auth", "login"), uuid.NewString(), map[string]any{
		"strategy":       "qr",
		"forceQr":        true,
		"timeoutSeconds": int(loginTimeout.Seconds()),
		"qrRefresh":      map[string]any{"mode": "auto", "maxRefreshes": 3},
	}, &op)
	if err != nil {
		l.Cancel()
		return nil, err
	}
	l.operation = op.ID
	return l, nil
}

type login struct {
	backend   *Backend
	account   string
	operation string
	ctx       context.Context
	stop      context.CancelFunc

	// These belong to Next.
	generation int
	scanned    bool

	mu       sync.Mutex
	username string
	ended    bool
}

func (l *login) Next(ctx context.Context) (wechat.LoginState, error) {
	var none wechat.LoginState
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(l.ctx, cancel)()
	b := l.backend
	for {
		var op operation
		err := b.api.get(ctx, path("accounts", l.account, "account-operations", l.operation), nil, &op)
		if l.ctx.Err() != nil {
			return none, wechat.ErrLoginExpired
		} else if err != nil {
			return none, err
		}
		switch op.State {
		case "succeeded":
			contact, err := l.complete(ctx)
			return wechat.LoginState{Account: contact}, err
		case "expired", "cancelled":
			return none, wechat.ErrLoginExpired
		case "failed", "rejected", "needs_login", "needs_review":
			return none, fmt.Errorf("WeChat refused the login: %s", op.why())
		case "awaiting_approval":
			if !l.scanned {
				l.scanned = true
				return wechat.LoginState{Scanned: true}, nil
			}
		default:
			if !op.Result.QRAvailable || op.Result.QRGeneration == l.generation {
				break
			}
			text, err := l.qr(ctx, op.Result.QRGeneration)
			if hasCode(err, "login_challenge_superseded") {
				continue
			} else if err != nil {
				return none, err
			}
			l.generation, l.scanned = op.Result.QRGeneration, false
			return wechat.LoginState{QR: text}, nil
		}
		if err = wait(ctx, pollInterval); err != nil && l.ctx.Err() != nil {
			return none, wechat.ErrLoginExpired
		} else if err != nil {
			return none, err
		}
	}
}

// qr reads the picture the daemon has, because apps draw the code themselves.
func (l *login) qr(ctx context.Context, generation int) (string, error) {
	data, _, err := l.backend.api.bytes(ctx, path("accounts", l.account, "account-operations", l.operation, "qr"),
		url.Values{"generation": {fmt.Sprint(generation)}}, 4<<20)
	if err != nil {
		return "", err
	}
	return readQR(data)
}

func readQR(data []byte) (string, error) {
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("WeChat's QR code isn't a picture: %w", err)
	}
	bitmap, err := gozxing.NewBinaryBitmapFromImage(img)
	if err != nil {
		return "", err
	}
	result, err := qrcode.NewQRCodeReader().Decode(bitmap, map[gozxing.DecodeHintType]any{
		gozxing.DecodeHintType_TRY_HARDER: true,
	})
	if err != nil {
		return "", fmt.Errorf("couldn't read WeChat's QR code: %w", err)
	}
	return result.GetText(), nil
}

// complete finds out who logged in.
func (l *login) complete(ctx context.Context) (*wechat.Contact, error) {
	b := l.backend
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var info accountInfo
	for {
		if err := b.api.get(ctx, path("accounts", l.account), nil, &info); err != nil {
			return nil, err
		} else if info.OwnUsername != "" {
			break
		}
		if wait(ctx, pollInterval) != nil {
			return nil, errors.New("WeChat never said whose account this is")
		}
	}
	l.mu.Lock()
	l.username = info.OwnUsername
	ended := l.ended
	l.mu.Unlock()
	if ended {
		return nil, wechat.ErrLoginExpired
	}
	if err := b.unmark(l.account); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.newest[info.OwnUsername] = l.account
	b.mu.Unlock()
	contact, err := b.self(ctx, l.account)
	if err != nil {
		// The name can come later. The login is what matters.
		b.log.Warn().Err(err).Msg("Failed to get the profile of a new WeChat login")
		contact = &wechat.Contact{ID: info.OwnUsername}
	}
	return contact, nil
}

func (b *Backend) self(ctx context.Context, account string) (*wechat.Contact, error) {
	var profile struct {
		Username       string `json:"username"`
		Alias          string `json:"alias"`
		Nickname       string `json:"nickname"`
		AvatarRevision string `json:"avatarRevision"`
	}
	if err := b.api.get(ctx, path("accounts", account, "profile"), nil, &profile); err != nil {
		return nil, err
	} else if profile.Username == "" {
		return nil, errors.New("the profile is empty")
	}
	contact := &wechat.Contact{ID: profile.Username, Alias: profile.Alias, Nickname: profile.Nickname}
	if profile.AvatarRevision != "" {
		contact.Avatar = selfAvatar + profile.AvatarRevision
	}
	return contact, nil
}

func (l *login) Cancel() {
	b := l.backend
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return
	}
	b.mu.Lock()
	inUse := l.username != "" && b.opened[l.username]
	b.mu.Unlock()
	l.ended = true
	l.stop()
	if inUse {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), signOutTimeout)
		defer cancel()
		if l.operation != "" {
			err := b.api.call(ctx, request{method: http.MethodDelete, path: path("accounts", l.account, "account-operations", l.operation)}, nil)
			if err != nil && !isStatus(err, http.StatusNotFound) {
				b.log.Warn().Err(err).Msg("Failed to cancel a WeChat login")
			}
		}
		b.discard(l.account)
	}()
}
