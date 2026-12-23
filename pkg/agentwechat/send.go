package agentwechat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

const (
	// A file and its caption together must take less than 5 minutes. After
	// that, bridgev2 stops holding back other events, and WeChat's copy of the
	// message would be posted as a new one.
	textTimeout  = time.Minute
	mediaTimeout = 210 * time.Second

	// maxInline is the largest picture or voice message. Larger ones go as
	// files.
	maxInline = 26214383
	// maxVoice is where WeChat cuts a voice message in two, which the bridge
	// would see as two messages.
	maxVoice = time.Minute
)

// sending is a text send or a media job.
type sending struct {
	ID    string `json:"id"`
	State string `json:"state"`

	// Text.
	ServerID       string `json:"serverId"`
	LocalMessageID string `json:"localMessageId"`
	ErrorCode      string `json:"errorCode"`

	// Media.
	ServerMessageID string `json:"serverMessageId"`
	Reason          string `json:"reason"`
	Result          *struct {
		MessageID       string   `json:"messageId"`
		MessageIDs      []string `json:"messageIds"`
		ServerMessageID string   `json:"serverMessageId"`
	} `json:"result"`
}

func (s *sending) serverID() string {
	id := first(s.ServerID, s.ServerMessageID)
	if id == "" && s.Result != nil {
		id = s.Result.ServerMessageID
	}
	return id
}

func (s *sending) localID() string {
	switch {
	case s.LocalMessageID != "":
		return s.LocalMessageID
	case s.Result == nil:
		return ""
	case s.Result.MessageID != "":
		return s.Result.MessageID
	case len(s.Result.MessageIDs) > 0:
		return s.Result.MessageIDs[0]
	}
	return ""
}

func uncertain(why any) error {
	return fmt.Errorf("%w: %v", wechat.ErrUncertain, why)
}

func (c *client) quote(ctx context.Context, chatID, messageID string) (map[string]string, error) {
	if ref, ok := strings.CutPrefix(messageID, localID); ok {
		return map[string]string{"messageId": ref}, nil
	}
	ref, err := c.findRef(ctx, chatID, messageID)
	if errors.Is(err, errMessageGone) {
		return map[string]string{"serverId": messageID}, nil
	} else if err != nil {
		return nil, err
	}
	return map[string]string{"messageId": ref, "serverId": messageID}, nil
}

func (c *client) SendText(ctx context.Context, chatID string, msg wechat.OutgoingText) (*wechat.Sent, error) {
	// The person giving up can't undo a send that has started.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), textTimeout)
	defer cancel()
	body := map[string]any{"kind": "text", "threadId": chatID, "text": msg.Text}
	if msg.ReplyTo != "" {
		quote, err := c.quote(ctx, chatID, msg.ReplyTo)
		if err != nil {
			return nil, err
		}
		body["quote"] = quote
	}
	if len(msg.Mentions) > 0 && wechat.IsGroup(chatID) {
		body["mentions"] = map[string]any{"userIds": msg.Mentions}
	}
	return c.send(ctx, body, "sends")
}

func (c *client) SendMedia(ctx context.Context, chatID string, msg wechat.OutgoingMedia) (*wechat.Sent, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mediaTimeout)
	defer cancel()
	source, err := c.upload(ctx, &msg)
	if err != nil {
		return nil, err
	}
	sent, err := c.sendUpload(ctx, chatID, source, &msg)
	if !errors.Is(err, wechat.ErrUncertain) {
		c.release(ctx, source)
	}
	return sent, err
}

// release deletes an upload, which the daemon would otherwise keep.
func (c *client) release(ctx context.Context, source string) {
	ctx = context.WithoutCancel(ctx)
	p, err := c.path(ctx, "uploads", source)
	if err == nil {
		err = c.api.call(ctx, request{method: http.MethodDelete, path: p}, nil)
	}
	if err != nil {
		c.log.Warn().Err(err).Msg("Failed to delete a file after sending it")
	}
}

func (c *client) sendUpload(ctx context.Context, chatID, source string, msg *wechat.OutgoingMedia) (*wechat.Sent, error) {
	kind := mediaKind(msg)
	body := map[string]any{"threadId": chatID, "kind": string(kind), "sourceId": source}
	switch kind {
	case wechat.KindImage:
		body["imageQuality"] = "original"
	case wechat.KindVideo:
		body["videoQuality"] = "normal"
	case wechat.KindSticker:
		preparation, err := c.prepareSticker(ctx, source)
		if err != nil {
			return nil, err
		}
		body = map[string]any{
			"threadId": chatID, "kind": "sticker",
			"source": map[string]string{"kind": "prepared", "preparationId": preparation},
		}
	}
	quoted := msg.ReplyTo != "" && kind != wechat.KindFile
	if quoted {
		quote, err := c.quote(ctx, chatID, msg.ReplyTo)
		if err != nil {
			return nil, err
		}
		body["quote"] = quote
	}
	sent, err := c.send(ctx, body, "media-jobs")
	if sent != nil {
		sent.Quoted = quoted
	}
	return sent, err
}

// mediaKind falls back to a plain file for what WeChat wouldn't show inline.
func mediaKind(msg *wechat.OutgoingMedia) wechat.Kind {
	mime, _, _ := strings.Cut(msg.MIME, ";")
	ok := false
	switch msg.Kind {
	case wechat.KindImage, wechat.KindSticker:
		switch mime {
		case "image/jpeg", "image/png", "image/gif", "image/webp":
			ok = len(msg.Data) <= maxInline
		}
	case wechat.KindVideo:
		switch mime {
		case "video/mp4", "video/quicktime", "video/3gpp", "video/3gpp2":
			ok = true
		}
	case wechat.KindVoice:
		ok = len(msg.Data) <= maxInline && msg.Duration <= maxVoice
	}
	if ok {
		return msg.Kind
	}
	return wechat.KindFile
}

func (c *client) upload(ctx context.Context, msg *wechat.OutgoingMedia) (string, error) {
	name := strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, msg.FileName)
	name = first(name, string(msg.Kind))
	mime := first(msg.MIME, "application/octet-stream")
	head := &bytes.Buffer{}
	form := multipart.NewWriter(head)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", multipart.FileContentDisposition("file", name))
	header.Set("Content-Type", mime)
	if _, err := form.CreatePart(header); err != nil {
		return "", err
	}
	tail := bytes.NewReader([]byte("\r\n--" + form.Boundary() + "--\r\n"))
	p, err := c.path(ctx, "uploads")
	if err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	err = c.api.call(ctx, request{
		method: http.MethodPost, path: p,
		raw: io.MultiReader(head, bytes.NewReader(msg.Data), tail), contentType: form.FormDataContentType(),
	}, &out)
	return out.ID, err
}

func (c *client) prepareSticker(ctx context.Context, source string) (string, error) {
	var job sending
	if err := c.post(ctx, &job, uuid.NewString(), map[string]string{"sourceId": source}, "sticker-preparations"); err != nil {
		return "", err
	}
	id := job.ID
	for {
		switch job.State {
		case "available", "succeeded", "completed":
			return id, nil
		case "failed", "cancelled", "expired", "unsupported", "needs_review":
			return "", fmt.Errorf("couldn't make a WeChat sticker of this: %s", first(job.Reason, job.State))
		}
		if err := wait(ctx, pollInterval); err != nil {
			return "", err
		}
		job = sending{}
		if err := c.get(ctx, &job, nil, "media-jobs", id); err != nil {
			return "", err
		}
	}
}

// send submits a message once and waits for WeChat to take it, until ctx runs
// out. Any error after WeChat may have seen it wraps ErrUncertain.
func (c *client) send(ctx context.Context, body map[string]any, jobs string) (*wechat.Sent, error) {
	key := uuid.NewString()
	var s sending
	err := c.post(ctx, &s, key, body, "sends")
	if refused(err) || errors.Is(err, wechat.ErrLoggedOut) {
		return nil, err
	} else if err != nil {
		// Only the answer may have been lost.
		if err = c.lookup(ctx, key, &s); err != nil {
			return nil, err
		}
	}
	id := s.ID
	for {
		switch s.State {
		case "accepted", "sent", "server_accepted", "succeeded", "completed", "available":
			return c.sent(ctx, &s, jobs)
		case "failed", "cancelled", "expired", "unsupported", "rejected":
			return nil, fmt.Errorf("WeChat didn't take the message: %s", first(s.ErrorCode, s.Reason, s.State))
		case "needs_review", "partial":
			return nil, uncertain(first(s.ErrorCode, s.Reason, s.State))
		}
		if err = wait(ctx, pollInterval); err != nil {
			return nil, uncertain("it took too long")
		}
		next := sending{}
		if err = c.get(ctx, &next, nil, jobs, id); refused(err) {
			return nil, uncertain(err)
		} else if err == nil {
			s = next
		}
	}
}

// lookup asks what became of a send whose answer got lost.
func (c *client) lookup(ctx context.Context, key string, into *sending) error {
	// The daemon may still be busy with it, or be starting again, so one "no"
	// proves nothing.
	const enough = 4
	missing := 0
	for try := 0; try < 10; try++ {
		if wait(ctx, time.Second) != nil {
			break
		}
		err := c.get(ctx, into, url.Values{"key": {key}}, "sends", "by-idempotency-key")
		if err == nil {
			return nil
		}
		if !hasCode(err, "not_found") || c.get(ctx, nil, nil) != nil {
			missing = 0
		} else if missing++; missing == enough {
			return errors.New("agent-wechat never got the message")
		}
	}
	return uncertain("agent-wechat didn't answer")
}

// sent turns an accepted send into the message WeChat has.
func (c *client) sent(ctx context.Context, s *sending, jobs string) (*wechat.Sent, error) {
	id := s.ID
	// WeChat's ID can come a moment after it's accepted. Without it, the
	// message couldn't be told from a new one later.
	for s.serverID() == "" {
		if wait(ctx, pollInterval) != nil {
			return nil, uncertain("it was accepted without an ID")
		}
		next := sending{}
		if err := c.get(ctx, &next, nil, jobs, id); err == nil {
			s = &next
		}
	}
	out := &wechat.Sent{ID: s.serverID(), Time: time.Now()}
	if local := s.localID(); local != "" {
		var m nativeMessage
		if err := c.get(ctx, &m, nil, "messages", local); err == nil && !m.CreatedAt.IsZero() {
			out.Time = m.CreatedAt
		}
	}
	return out, nil
}
