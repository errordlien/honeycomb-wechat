package connector

import (
	"context"
	"errors"
	"fmt"
	"html"
	"mime"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

// convertLive converts a message that has just arrived.
func (c *Client) convertLive(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *wechat.Message) (*bridgev2.ConvertedMessage, error) {
	return c.convert(ctx, portal, intent, msg), nil
}

// convert always returns something to show, so no message goes missing
// without a trace.
func (c *Client) convert(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *wechat.Message) *bridgev2.ConvertedMessage {
	var content *event.MessageEventContent
	kind := event.EventMessage
	switch msg.Kind {
	case wechat.KindText:
		content = &event.MessageEventContent{MsgType: event.MsgText, Body: msg.Text}
	case wechat.KindNotice:
		content = &event.MessageEventContent{MsgType: event.MsgNotice, Body: msg.Text}
	case wechat.KindLink:
		content = linkContent(msg)
	case wechat.KindLocation:
		content = locationContent(msg)
	case wechat.KindImage, wechat.KindSticker, wechat.KindVoice, wechat.KindVideo, wechat.KindFile:
		var err error
		content, err = c.convertMedia(ctx, portal, intent, msg)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("kind", string(msg.Kind)).Msg("Failed to bridge WeChat media")
			content = mediaFailed(msg, err)
		} else if msg.Kind == wechat.KindSticker {
			kind = event.EventSticker
			content.MsgType = ""
		}
	default:
		content = unsupported(msg)
	}
	if msg.MentionsMe {
		content.Mentions = &event.Mentions{UserIDs: []id.UserID{c.login.UserMXID}}
	}
	out := &bridgev2.ConvertedMessage{
		Parts: []*bridgev2.ConvertedMessagePart{{Type: kind, Content: content}},
	}
	if msg.ReplyTo != "" {
		target := networkid.MessageID(msg.ReplyTo)
		out.ReplyTo = &networkid.MessageOptionalPartID{MessageID: target}
		if !c.knowsMessage(ctx, target) {
			quoteInline(content, msg.QuotedText)
		}
	}
	return out
}

func (c *Client) knowsMessage(ctx context.Context, id networkid.MessageID) bool {
	existing, err := c.connector.Bridge.DB.Message.GetFirstPartByID(ctx, c.login.ID, id)
	return err == nil && existing != nil
}

// quoteInline puts the quoted text in the message itself, for a reply to
// something the bridge never saw.
func quoteInline(content *event.MessageEventContent, quoted string) {
	quoted = strings.TrimSpace(quoted)
	if quoted == "" || content.MsgType != event.MsgText {
		return
	}
	formatted := content.FormattedBody
	if formatted == "" {
		formatted = event.TextToHTML(content.Body)
	}
	content.Format = event.FormatHTML
	content.FormattedBody = "<blockquote>" + event.TextToHTML(quoted) + "</blockquote>" + formatted
	content.Body = "> " + strings.ReplaceAll(quoted, "\n", "\n> ") + "\n\n" + content.Body
}

func linkContent(msg *wechat.Message) *event.MessageEventContent {
	link := msg.Link
	if link == nil || link.URL == "" {
		return unsupported(msg)
	}
	title := link.Title
	if title == "" {
		title = link.URL
	}
	content := &event.MessageEventContent{MsgType: event.MsgText, Body: title + "\n" + link.URL}
	formatted := html.EscapeString(title)
	// The address comes from a stranger, so only web links become clickable.
	if strings.HasPrefix(link.URL, "https://") || strings.HasPrefix(link.URL, "http://") {
		formatted = fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(link.URL), formatted)
	}
	if link.Description != "" {
		content.Body += "\n" + link.Description
		formatted += "<br>" + event.TextToHTML(link.Description)
	}
	content.Format = event.FormatHTML
	content.FormattedBody = formatted
	return content
}

func locationContent(msg *wechat.Message) *event.MessageEventContent {
	loc := msg.Location
	if loc == nil {
		return unsupported(msg)
	}
	name := loc.Name
	if name == "" {
		name = "Location"
	}
	return &event.MessageEventContent{
		MsgType: event.MsgLocation,
		Body:    name,
		GeoURI:  fmt.Sprintf("geo:%.6f,%.6f", loc.Latitude, loc.Longitude),
	}
}

func unsupported(msg *wechat.Message) *event.MessageEventContent {
	what := strings.TrimSpace(msg.Text)
	if what == "" {
		what = "a message"
	}
	return &event.MessageEventContent{
		MsgType: event.MsgNotice,
		Body:    fmt.Sprintf("%s. Open WeChat on your phone to see it.", capitalise(what)),
	}
}

func mediaFailed(msg *wechat.Message, err error) *event.MessageEventContent {
	what := string(msg.Kind)
	if msg.FileName != "" {
		what += " " + msg.FileName
	}
	body := fmt.Sprintf("Couldn't fetch this %s from WeChat. Open WeChat on your phone to see it.", what)
	if errors.Is(err, wechat.ErrMediaGone) {
		body = fmt.Sprintf("This %s has expired on WeChat.", what)
	}
	return &event.MessageEventContent{MsgType: event.MsgNotice, Body: body}
}

func capitalise(s string) string {
	r := []rune(s)
	return strings.ToUpper(string(r[:1])) + string(r[1:])
}

func (c *Client) convertMedia(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *wechat.Message) (*event.MessageEventContent, error) {
	file, err := c.wechat.Download(ctx, msg)
	if err != nil {
		return nil, fmt.Errorf("failed to download: %w", err)
	}
	duration := msg.Duration
	if file.Duration > 0 {
		duration = file.Duration
	}
	name := msg.FileName
	if name == "" {
		name = string(msg.Kind)
		if exts, _ := mime.ExtensionsByType(file.MIME); len(exts) > 0 {
			name += exts[0]
		}
	}
	content := &event.MessageEventContent{
		Body: name,
		Info: &event.FileInfo{
			MimeType: file.MIME,
			Size:     len(file.Data),
			Width:    file.Width,
			Height:   file.Height,
			Duration: int(duration.Milliseconds()),
		},
	}
	switch msg.Kind {
	case wechat.KindImage, wechat.KindSticker:
		content.MsgType = event.MsgImage
	case wechat.KindVideo:
		content.MsgType = event.MsgVideo
	case wechat.KindVoice:
		content.MsgType = event.MsgAudio
		content.MSC3245Voice = &event.MSC3245Voice{}
		content.MSC1767Audio = &event.MSC1767Audio{Duration: int(duration.Milliseconds())}
	default:
		content.MsgType = event.MsgFile
	}
	content.URL, content.File, err = intent.UploadMedia(ctx, portal.MXID, file.Data, name, file.MIME)
	if err != nil {
		return nil, fmt.Errorf("failed to upload to Matrix: %w", err)
	}
	return content, nil
}

// FetchMessages fills a new room with recent messages, and catches up after
// the bridge was off.
func (c *Client) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	resp := &bridgev2.FetchMessagesResponse{Forward: params.Forward, AggressiveDeduplication: true}
	if !params.Forward {
		// Homeservers can't insert messages before existing ones.
		return resp, nil
	}
	var since time.Time
	if params.AnchorMessage != nil {
		// WeChat's times are whole seconds, so more messages can share the
		// last one's.
		since = params.AnchorMessage.Timestamp.Truncate(time.Second)
	}
	messages, err := c.wechat.History(ctx, string(params.Portal.ID), since, params.Count)
	if err != nil {
		return nil, err
	}
	for _, msg := range messages {
		id := networkid.MessageID(msg.ID)
		if c.knowsMessage(ctx, id) {
			continue
		}
		sender := c.sender(msg.SenderID)
		intent, ok := params.Portal.GetIntentFor(ctx, sender, c.login, bridgev2.RemoteEventMessage)
		if !ok {
			continue
		}
		resp.Messages = append(resp.Messages, &bridgev2.BackfillMessage{
			ConvertedMessage: c.convert(ctx, params.Portal, intent, msg),
			Sender:           sender,
			ID:               id,
			Timestamp:        msg.Time,
		})
	}
	return resp, nil
}
