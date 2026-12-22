package connector

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/util/jsontime"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

const (
	maxTextLength = 2000
	maxFileSize   = 100 * 1024 * 1024
	// recallWindow is how long WeChat lets people take a message back.
	recallWindow = 2 * time.Minute
)

var errRecallTooLate = bridgev2.WrapErrorInStatus(errors.New("WeChat only lets you take back a message within 2 minutes")).
	WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).WithErrorReason(event.MessageStatusTooOld)

func anyFile(mimes ...string) *event.FileFeatures {
	types := make(map[string]event.CapabilitySupportLevel, len(mimes))
	for _, m := range mimes {
		types[m] = event.CapLevelFullySupported
	}
	return &event.FileFeatures{
		MimeTypes: types,
		// WeChat has no captions, so the text follows as its own message.
		Caption:          event.CapLevelPartialSupport,
		MaxCaptionLength: maxTextLength,
		MaxSize:          maxFileSize,
	}
}

var roomFeatures = &event.RoomFeatures{
	ID:            "net.hive.wechat.capabilities.1",
	MaxTextLength: maxTextLength,
	File: event.FileFeatureMap{
		event.MsgImage:      anyFile("image/jpeg", "image/png", "image/gif", "image/webp"),
		event.MsgVideo:      anyFile("video/mp4", "video/quicktime"),
		event.MsgAudio:      anyFile("*/*"),
		event.MsgFile:       anyFile("*/*"),
		event.CapMsgVoice:   anyFile("audio/ogg", "audio/mpeg", "audio/mp4", "audio/wav"),
		event.CapMsgGIF:     anyFile("image/gif", "video/mp4"),
		event.CapMsgSticker: anyFile("image/png", "image/gif", "image/webp", "image/jpeg"),
	},
	Reply:        event.CapLevelFullySupported,
	Edit:         event.CapLevelRejected,
	Reaction:     event.CapLevelRejected,
	Delete:       event.CapLevelFullySupported,
	DeleteMaxAge: &jsontime.Seconds{Duration: recallWindow},
	ReadReceipts: true,
}

func (c *Client) GetCapabilities(context.Context, *bridgev2.Portal) *event.RoomFeatures {
	return roomFeatures
}

func (c *Client) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	chatID := string(msg.Portal.ID)
	var replyTo string
	if msg.ReplyTo != nil {
		replyTo = string(msg.ReplyTo.ID)
	}
	var sent *wechat.Sent
	var err error
	switch msg.Content.MsgType {
	case event.MsgText, event.MsgNotice:
		sent, err = c.wechat.SendText(ctx, chatID, wechat.OutgoingText{Text: msg.Content.Body, ReplyTo: replyTo})
	case event.MsgEmote:
		sent, err = c.wechat.SendText(ctx, chatID, wechat.OutgoingText{Text: "* " + msg.Content.Body, ReplyTo: replyTo})
	case event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile, event.CapMsgSticker:
		sent, err = c.sendMedia(ctx, chatID, replyTo, msg.Content)
	default:
		return nil, bridgev2.ErrUnsupportedMessageType
	}
	if err != nil {
		return nil, sendError(err)
	}
	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        networkid.MessageID(sent.ID),
			SenderID:  networkid.UserID(c.login.ID),
			Timestamp: sent.Time,
		},
	}, nil
}

func (c *Client) sendMedia(ctx context.Context, chatID, replyTo string, content *event.MessageEventContent) (*wechat.Sent, error) {
	data, err := c.connector.Bridge.Bot.DownloadMedia(ctx, content.URL, content.File)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
	}
	out := wechat.OutgoingMedia{Kind: outgoingKind(content), Data: data, FileName: content.GetFileName()}
	if info := content.Info; info != nil {
		out.MIME = info.MimeType
		out.Duration = time.Duration(info.Duration) * time.Millisecond
		out.Width, out.Height = info.Width, info.Height
	}
	sent, err := c.wechat.SendMedia(ctx, chatID, out)
	if err != nil {
		return nil, err
	}
	if caption := content.GetCaption(); caption != "" && content.MsgType != event.CapMsgSticker {
		text, err := c.wechat.SendText(ctx, chatID, wechat.OutgoingText{Text: caption, ReplyTo: replyTo})
		if err != nil {
			return nil, &captionError{err}
		}
		// Both arrived as one Matrix message, so the text's echo is dropped.
		c.skipEcho(networkid.MessageID(text.ID))
	}
	return sent, nil
}

func outgoingKind(content *event.MessageEventContent) wechat.Kind {
	switch content.MsgType {
	case event.MsgImage:
		return wechat.KindImage
	case event.MsgVideo:
		return wechat.KindVideo
	case event.MsgAudio:
		if content.MSC3245Voice != nil {
			return wechat.KindVoice
		}
	case event.CapMsgSticker:
		return wechat.KindSticker
	}
	return wechat.KindFile
}

// captionError says a file went out but the text under it didn't.
type captionError struct{ err error }

func (e *captionError) Error() string {
	return "the file was sent, but its caption wasn't: " + e.err.Error()
}
func (e *captionError) Unwrap() error { return e.err }

// sendError marks sends that may have gone through, so no app offers a retry
// that would send them twice.
func sendError(err error) error {
	var caption *captionError
	switch {
	case errors.As(err, &caption):
		return bridgev2.WrapErrorInStatus(err).WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).
			WithStatus(event.MessageStatusFail).WithErrorReason(event.MessageStatusGenericError)
	case errors.Is(err, wechat.ErrUncertain):
		return bridgev2.WrapErrorInStatus(err).WithErrorAsMessage().WithIsCertain(false).WithSendNotice(true).
			WithStatus(event.MessageStatusFail).WithErrorReason(event.MessageStatusGenericError)
	}
	return err
}

func (c *Client) skipEcho(id networkid.MessageID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.skipEchoes[id] = struct{}{}
}

func (c *Client) takeSkippedEcho(id networkid.MessageID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.skipEchoes[id]
	delete(c.skipEchoes, id)
	return ok
}

func (c *Client) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	target := msg.TargetMessage
	if target.SenderID != networkid.UserID(c.login.ID) {
		return bridgev2.WrapErrorInStatus(errors.New("WeChat only lets you take back your own messages")).
			WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).WithErrorReason(event.MessageStatusNoPermission)
	} else if time.Since(target.Timestamp) > recallWindow {
		return errRecallTooLate
	}
	return c.wechat.Recall(ctx, string(msg.Portal.ID), string(target.ID))
}

func (c *Client) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	return c.wechat.MarkRead(ctx, string(msg.Portal.ID), msg.ReadUpTo)
}
