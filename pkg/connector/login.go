package connector

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

const (
	stepQR       = "net.hive.wechat.qr"
	stepApprove  = "net.hive.wechat.approve"
	stepComplete = "net.hive.wechat.complete"
)

type qrLogin struct {
	connector *Connector
	user      *bridgev2.User

	mu        sync.Mutex
	session   wechat.Login
	cancelled bool
}

var _ bridgev2.LoginProcessDisplayAndWait = (*qrLogin)(nil)

func (l *qrLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	session, err := l.connector.Backend.StartLogin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to start WeChat login: %w", err)
	}
	l.mu.Lock()
	l.session = session
	cancelled := l.cancelled
	l.mu.Unlock()
	if cancelled {
		session.Cancel()
		return nil, bridgev2.ErrLoginCancelled
	}
	return l.next(ctx, session)
}

// Wait returns the next step: a fresh QR code when the old one expires, the
// approval prompt once it's scanned, then the finished login.
func (l *qrLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	l.mu.Lock()
	session := l.session
	l.mu.Unlock()
	if session == nil {
		return nil, bridgev2.ErrLoginCancelled
	}
	return l.next(ctx, session)
}

func (l *qrLogin) Cancel() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cancelled = true
	if l.session != nil {
		l.session.Cancel()
	}
}

func (l *qrLogin) next(ctx context.Context, session wechat.Login) (*bridgev2.LoginStep, error) {
	state, err := session.Next(ctx)
	if err != nil {
		// Whoever is waiting has gone or been told it failed, so an approval
		// from the phone after this would sign in a session nobody owns.
		session.Cancel()
	}
	if errors.Is(err, wechat.ErrLoginExpired) {
		return nil, bridgev2.ErrLoginTimedOut
	} else if err != nil {
		return nil, fmt.Errorf("WeChat login failed: %w", err)
	}
	switch {
	case state.Account != nil:
		step, err := l.finish(ctx, state.Account)
		if err != nil {
			session.Cancel()
		}
		return step, err
	case state.Scanned:
		return &bridgev2.LoginStep{
			Type:         bridgev2.LoginStepTypeDisplayAndWait,
			StepID:       stepApprove,
			Instructions: l10n.Unlocalized("Approve the login in WeChat on your phone"),
			DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
				Type: bridgev2.LoginDisplayTypeNothing,
			},
		}, nil
	case state.QR != "":
		return &bridgev2.LoginStep{
			Type:         bridgev2.LoginStepTypeDisplayAndWait,
			StepID:       stepQR,
			Instructions: l10n.Unlocalized("In WeChat on your phone, tap + then Scan, and scan this code"),
			DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
				Type: bridgev2.LoginDisplayTypeQR,
				Data: state.QR,
			},
		}, nil
	}
	return nil, errors.New("WeChat login returned an empty state")
}

func (l *qrLogin) finish(ctx context.Context, account *wechat.Contact) (*bridgev2.LoginStep, error) {
	login, err := l.user.NewLogin(ctx, &database.UserLogin{
		ID:         networkid.UserLoginID(account.ID),
		RemoteName: account.PublicName(),
		RemoteProfile: status.RemoteProfile{
			Name:     account.PublicName(),
			Username: account.Alias,
		},
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to save WeChat login: %w", err)
	}
	go login.Client.Connect(login.Log.WithContext(l.connector.Bridge.BackgroundCtx))
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       stepComplete,
		Instructions: l10n.Unlocalized("Logged in to WeChat as " + account.PublicName()),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: login.ID,
			UserLogin:   login,
		},
	}, nil
}
