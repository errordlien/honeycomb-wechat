package connector

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"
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

var errTooLong = bridgev2.WrapErrorInStatus(fmt.Errorf("WeChat messages can't be longer than %d characters", maxTextLength)).
	WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).WithErrorReason(event.MessageStatusUnsupported)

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
	// A plain file sent as a reply arrives without its quote.
	Reply:        event.CapLevelPartialSupport,
	Edit:         event.CapLevelRejected,
	Reaction:     event.CapLevelRejected,
	Delete:       event.CapLevelFullySupported,
	DeleteMaxAge: &jsontime.Seconds{Duration: recallWindow},
	ReadReceipts: true,

	TypingNotifications: true,
}

func (c *Client) GetCapabilities(context.Context, *bridgev2.Portal) *event.RoomFeatures {
	return roomFeatures
}

func (c *Client) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	var replyTo string
	if msg.ReplyTo != nil {
		replyTo = string(msg.ReplyTo.ID)
	}
	text := wechat.OutgoingText{Text: msg.Content.Body, ReplyTo: replyTo, Mentions: c.mentions(msg.Content)}
	switch msg.Content.MsgType {
	case event.MsgText, event.MsgNotice:
	case event.MsgEmote:
		text.Text = "* " + text.Text
	case event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile, event.CapMsgSticker:
		return c.sendMedia(ctx, msg, replyTo)
	default:
		return nil, bridgev2.ErrUnsupportedMessageType
	}
	if utf8.RuneCountInString(text.Text) > maxTextLength {
		return nil, errTooLong
	}
	sent, err := c.wechat.SendText(ctx, string(msg.Portal.ID), text)
	if err != nil {
		return nil, sendError(err)
	}
	return &bridgev2.MatrixMessageResponse{DB: c.sentMessage(sent)}, nil
}

// mentions returns the WeChat IDs of the people a message names.
func (c *Client) mentions(content *event.MessageEventContent) (ids []string) {
	if content.Mentions == nil {
		return nil
	}
	for _, mxid := range content.Mentions.UserIDs {
		if ghost, ok := c.connector.Bridge.Matrix.ParseGhostMXID(mxid); ok {
			ids = append(ids, string(ghost))
		}
	}
	return ids
}

func (c *Client) sentMessage(sent *wechat.Sent) *database.Message {
	return &database.Message{
		ID:        networkid.MessageID(sent.ID),
		SenderID:  networkid.UserID(c.login.ID),
		Timestamp: sent.Time,
		Metadata:  &MessageMetadata{},
	}
}

func (c *Client) sendMedia(ctx context.Context, msg *bridgev2.MatrixMessage, replyTo string) (*bridgev2.MatrixMessageResponse, error) {
	content := msg.Content
	caption := content.GetCaption()
	if content.MsgType == event.CapMsgSticker {
		caption = ""
	}
	if utf8.RuneCountInString(caption) > maxTextLength {
		return nil, errTooLong
	}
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
	out.ReplyTo = replyTo
	chatID := string(msg.Portal.ID)
	sent, err := c.wechat.SendMedia(ctx, chatID, out)
	if err != nil {
		return nil, sendError(err)
	}
	media := c.sentMessage(sent)
	resp := &bridgev2.MatrixMessageResponse{DB: media}
	if caption == "" {
		return resp, nil
	}
	if sent.Quoted {
		replyTo = ""
	}
	text, err := c.wechat.SendText(ctx, chatID, wechat.OutgoingText{Text: caption, ReplyTo: replyTo, Mentions: c.mentions(content)})
	if err != nil {
		// The file is out, so the message as a whole can't be called failed.
		c.reportCaption(ctx, msg.Portal, err)
		return resp, nil
	}
	media.Metadata = &MessageMetadata{CaptionID: networkid.MessageID(text.ID)}
	resp.PostSave = func(ctx context.Context, saved *database.Message) {
		// Remembering the text without an event of its own stops WeChat's echo
		// of it, or a later catch-up, from posting it again.
		row := c.sentMessage(text)
		row.Room = saved.Room
		row.SenderMXID = saved.SenderMXID
		row.SetFakeMXID()
		if err := c.connector.Bridge.DB.Message.Insert(ctx, row); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save caption message")
		}
	}
	return resp, nil
}

// reportCaption tells the room that a file went out but the text under it
// didn't, or may not have.
func (c *Client) reportCaption(ctx context.Context, portal *bridgev2.Portal, sendErr error) {
	zerolog.Ctx(ctx).Err(sendErr).Msg("Failed to send caption")
	body := "Your file was sent, but the text with it wasn't."
	if errors.Is(sendErr, wechat.ErrUncertain) {
		body = "Your file was sent, but WeChat didn't confirm the text with it. Check WeChat before sending it again."
	}
	_, err := c.connector.Bridge.Bot.SendMessage(ctx, portal.MXID, event.EventMessage, &event.Content{
		Parsed: &event.MessageEventContent{MsgType: event.MsgNotice, Body: body},
	}, nil)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to report unsent caption")
	}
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

// sendError marks sends that may have gone through, so no app offers a retry
// that would send them twice.
func sendError(err error) error {
	if errors.Is(err, wechat.ErrUncertain) {
		return bridgev2.WrapErrorInStatus(err).WithErrorAsMessage().WithIsCertain(false).WithSendNotice(true).
			WithStatus(event.MessageStatusFail).WithErrorReason(event.MessageStatusGenericError)
	}
	return err
}

func (c *Client) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	target := msg.TargetMessage
	if target.SenderID != networkid.UserID(c.login.ID) {
		return bridgev2.WrapErrorInStatus(errors.New("WeChat only lets you take back your own messages")).
			WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).WithErrorReason(event.MessageStatusNoPermission)
	} else if time.Since(target.Timestamp) > recallWindow {
		return errRecallTooLate
	}
	chatID := string(msg.Portal.ID)
	err := c.wechat.Recall(ctx, chatID, string(target.ID))
	if meta, ok := target.Metadata.(*MessageMetadata); ok && meta.CaptionID != "" {
		// Try both, so one failure doesn't leave the other behind.
		err = errors.Join(err, c.wechat.Recall(ctx, chatID, string(meta.CaptionID)))
	}
	return err
}

func (c *Client) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	return c.wechat.MarkRead(ctx, string(msg.Portal.ID), msg.ReadUpTo)
}

func (c *Client) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	return c.wechat.Typing(ctx, string(msg.Portal.ID), msg.IsTyping)
}
