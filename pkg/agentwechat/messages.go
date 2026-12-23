package agentwechat

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

// WeChat's message types. App messages share one type and have a subtype.
const (
	typeText         = 1
	typeImage        = 3
	typeVoice        = 34
	typeContactCard  = 42
	typeVideo        = 43
	typeSticker      = 47
	typeLocation     = 48
	typeApp          = 49
	typeCall         = 50
	typeShortVideo   = 62
	typeWeComCard    = 66
	typeSupportCard  = 67
	typeSystem       = 10000
	typeSystemRecall = 10002

	appText          = 1
	appFile          = 6
	appSticker       = 8
	appChatHistory   = 19
	appHistoryStub   = 40
	appGroupNote     = 53
	appQuote         = 57
	appPat           = 62
	appUploading     = 74
	appAnnouncement  = 87
	appFile2         = 130
	appUploading2    = 131
	appTransfer      = 2000
	appRedPacket     = 2001
	appRelativeCard  = 2002
	appTransferOther = 2011
)

// localID marks the ID of a message that WeChat's servers gave none.
const localID = "local:"

type nativeMessage struct {
	ID             string    `json:"id"`
	ServerID       string    `json:"serverId"`
	ThreadID       string    `json:"threadId"`
	SenderID       string    `json:"senderId"`
	Direction      string    `json:"direction"`
	Type           int       `json:"type"`
	AppMessageType int       `json:"appMessageType"`
	Body           string    `json:"body"`
	CreatedAt      time.Time `json:"createdAt"`
	Quote          *struct {
		ServerID     string `json:"serverId"`
		EmbeddedText string `json:"embeddedText"`
	} `json:"quote"`
	Link *struct {
		URL             string `json:"url"`
		Title           string `json:"title"`
		Description     string `json:"description"`
		DurationSeconds int    `json:"durationSeconds"`
	} `json:"link"`
	Location *struct {
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		Name      string  `json:"name"`
		Address   string  `json:"address"`
	} `json:"location"`
	Mentions struct {
		All  bool `json:"all"`
		Self bool `json:"self"`
	} `json:"mentions"`
	Recall *struct{} `json:"recall"`
}

func (m *nativeMessage) publicID() string {
	if m.ServerID != "" && m.ServerID != "0" {
		return m.ServerID
	}
	return localID + m.ID
}

// systemSender is who a line comes from when nobody sent it. A one-to-one
// chat has only one other person in it.
func systemSender(chatID string) string {
	if wechat.IsGroup(chatID) {
		return wechat.TeamID
	}
	return chatID
}

func (c *client) sender(m *nativeMessage) string {
	switch {
	case m.Direction == "outgoing":
		return c.id
	case m.SenderID != "":
		return m.SenderID
	}
	return systemSender(m.ThreadID)
}

// message fetches one message. It's nil if there is nothing to show.
func (c *client) message(ctx context.Context, ref string) (*wechat.Message, error) {
	if ref == "" {
		return nil, nil
	}
	var m nativeMessage
	err := c.get(ctx, &m, nil, "messages", ref)
	if isStatus(err, http.StatusNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return c.convert(&m), nil
}

func (c *client) convert(m *nativeMessage) *wechat.Message {
	if m.Recall != nil || m.Type == typeSystemRecall || m.ThreadID == "" {
		return nil
	}
	if m.Direction == "outgoing" && strings.HasPrefix(m.publicID(), localID) {
		// Still being sent, by the bridge itself.
		return nil
	}
	out := &wechat.Message{
		ID:       m.publicID(),
		ChatID:   m.ThreadID,
		SenderID: c.sender(m),
		Time:     m.CreatedAt,
		Text:     strings.TrimSpace(m.Body),
		Ref:      m.ID,

		MentionsMe: m.Direction != "outgoing" && (m.Mentions.Self || m.Mentions.All),
	}
	switch m.Type {
	case typeText:
		out.Kind = wechat.KindText
	case typeImage:
		out.Kind = wechat.KindImage
	case typeVoice:
		out.Kind = wechat.KindVoice
	case typeVideo, typeShortVideo:
		out.Kind = wechat.KindVideo
	case typeSticker:
		out.Kind = wechat.KindSticker
	case typeLocation:
		out.Kind = wechat.KindOther
		if loc := m.Location; loc != nil {
			out.Kind = wechat.KindLocation
			out.Location = &wechat.Location{Latitude: loc.Latitude, Longitude: loc.Longitude, Name: first(loc.Name, loc.Address)}
		}
	case typeCall, typeSystem:
		out.Kind = wechat.KindNotice
	case typeApp:
		if !convertApp(m, out) {
			return nil
		}
	case typeContactCard, typeWeComCard, typeSupportCard:
		out.Kind = wechat.KindOther
		out.Text = describe("a contact card", out.Text)
	default:
		out.Kind = wechat.KindOther
	}
	if out.Text == "" && (out.Kind == wechat.KindText || out.Kind == wechat.KindNotice) {
		if out.Kind == wechat.KindNotice {
			return nil
		}
		out.Kind = wechat.KindOther
	}
	if m.Quote != nil && m.Quote.ServerID != "" && m.Quote.ServerID != "0" {
		out.ReplyTo, out.QuotedText = m.Quote.ServerID, m.Quote.EmbeddedText
	}
	return out
}

// convertApp fills in an app message. It returns false for one that only
// announces another.
func convertApp(m *nativeMessage, out *wechat.Message) bool {
	switch m.AppMessageType {
	case appUploading, appUploading2:
		// The same message becomes the file once it's uploaded.
		return false
	case appFile, appFile2:
		out.Kind = wechat.KindFile
		return true
	case appSticker:
		out.Kind = wechat.KindSticker
		return true
	case appPat:
		out.Kind = wechat.KindNotice
		return true
	case appText, appQuote, appGroupNote, appAnnouncement, appChatHistory, appHistoryStub:
		out.Kind = wechat.KindText
		return true
	case appTransfer, appTransferOther:
		out.Kind, out.Text = wechat.KindOther, describe("a money transfer", out.Text)
		return true
	case appRedPacket:
		out.Kind, out.Text = wechat.KindOther, describe("a red packet", out.Text)
		return true
	case appRelativeCard:
		out.Kind, out.Text = wechat.KindOther, describe("a Relative Card", out.Text)
		return true
	}
	if m.Link != nil && m.Link.URL != "" {
		out.Kind = wechat.KindLink
		out.Link = &wechat.Link{URL: m.Link.URL, Title: m.Link.Title, Description: m.Link.Description}
		return true
	}
	out.Kind = wechat.KindOther
	if m.Link != nil {
		out.Text = first(m.Link.Title, out.Text)
	}
	return true
}

func describe(what, detail string) string {
	if detail == "" {
		return what
	}
	return what + " (" + detail + ")"
}

func (c *client) History(ctx context.Context, chatID string, since time.Time, limit int) ([]*wechat.Message, error) {
	p, err := c.path(ctx, "threads", chatID, "messages")
	if err != nil || limit <= 0 {
		return nil, err
	}
	var out []*wechat.Message
	// Newest first.
	err = each(ctx, c.api, p, nil, func(m *nativeMessage) bool {
		if m.CreatedAt.Before(since) {
			return false
		}
		if msg := c.convert(m); msg != nil {
			out = append(out, msg)
		}
		return len(out) < limit
	})
	if err != nil {
		return nil, err
	}
	slices.Reverse(out)
	slices.SortStableFunc(out, func(a, b *wechat.Message) int { return a.Time.Compare(b.Time) })
	return out, nil
}

var errMessageGone = errors.New("agent-wechat doesn't have that message any more")

// findRef returns the daemon's own ID for a message that the bridge knows by
// WeChat's. Only recent ones are looked for.
func (c *client) findRef(ctx context.Context, chatID, messageID string) (string, error) {
	p, err := c.path(ctx, "threads", chatID, "messages")
	if err != nil {
		return "", err
	}
	const furthest = 1000
	seen, ref := 0, ""
	err = each(ctx, c.api, p, nil, func(m *nativeMessage) bool {
		seen++
		if m.publicID() == messageID {
			ref = m.ID
		}
		return ref == "" && seen < furthest
	})
	if err != nil {
		return "", err
	} else if ref == "" {
		return "", errMessageGone
	}
	return ref, nil
}
