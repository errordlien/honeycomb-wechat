// Package wechat describes what the bridge needs from WeChat, without saying
// how it is reached. The connector only uses these types, so the way into
// WeChat can be replaced without touching the Matrix side.
package wechat

import (
	"context"
	"errors"
	"strings"
	"time"
)

var (
	// ErrLoggedOut means WeChat ended the session and a new QR login is needed.
	ErrLoggedOut = errors.New("WeChat ended this session")
	// ErrLoginExpired means the QR code or the approval on the phone timed out.
	ErrLoginExpired = errors.New("the WeChat login timed out")
	// ErrUncertain wraps a send whose outcome is unknown. WeChat may have
	// accepted it, so it must never be retried automatically.
	ErrUncertain = errors.New("WeChat didn't confirm whether the message was sent")
	// ErrMediaGone means WeChat no longer has the file.
	ErrMediaGone = errors.New("WeChat no longer has this file")
)

// Backend is a way into WeChat. It can hold several accounts.
type Backend interface {
	// StartLogin begins a QR login.
	StartLogin(ctx context.Context) (Login, error)
	// Open returns the client for an account that has logged in before. It
	// must not touch the network.
	Open(accountID string) (Client, error)
}

// Login is one QR login in progress.
type Login interface {
	// Next blocks until something changes and returns the new state. The first
	// call returns a QR code. It returns ErrLoginExpired when time runs out.
	Next(ctx context.Context) (LoginState, error)
	// Cancel gives up. It may be called at any time, more than once. If the
	// phone has already approved the login, it also ends the new session,
	// unless Open has handed out a client for that account.
	Cancel()
}

// LoginState has exactly one field set.
type LoginState struct {
	// QR is the text to show as a QR code. It replaces any earlier one.
	QR string
	// Scanned is true once the phone has scanned the code and is asking the
	// person to approve.
	Scanned bool
	// Account is set when the login is complete.
	Account *Contact
}

// Client is one logged-in WeChat account.
type Client interface {
	// Connect starts receiving in the background. handler is called for one
	// event at a time, in order, until Disconnect returns. The client keeps
	// trying by itself when it can't connect or loses the connection, and
	// reports each change as a ConnectionEvent.
	Connect(ctx context.Context, handler func(Event))
	Disconnect()
	// Logout ends the session on WeChat's side.
	Logout(ctx context.Context) error

	Contact(ctx context.Context, id string) (*Contact, error)
	Contacts(ctx context.Context) ([]*Contact, error)
	Group(ctx context.Context, id string) (*Group, error)
	// Chats lists chats with messages, the most recent first.
	Chats(ctx context.Context) ([]Chat, error)
	// Avatar downloads the picture that an Avatar field names.
	Avatar(ctx context.Context, ref string) ([]byte, error)

	SendText(ctx context.Context, chatID string, msg OutgoingText) (*Sent, error)
	SendMedia(ctx context.Context, chatID string, msg OutgoingMedia) (*Sent, error)
	// Recall takes back one of the account's own messages.
	Recall(ctx context.Context, chatID, messageID string) error
	// Typing shows or hides "typing" in a one-to-one chat. Groups have none.
	Typing(ctx context.Context, chatID string, typing bool) error
	// MarkRead marks everything in the chat up to a time as read.
	MarkRead(ctx context.Context, chatID string, upTo time.Time) error

	// Download fetches a message's media.
	Download(ctx context.Context, msg *Message) (*File, error)
	// History returns up to limit of the newest messages sent at or after a
	// time (the zero time for no bound), oldest first.
	History(ctx context.Context, chatID string, since time.Time, limit int) ([]*Message, error)
}

// Chat is an entry in the chat list.
type Chat struct {
	ID          string
	LastMessage time.Time
}

// Contact is a person or official account.
type Contact struct {
	// ID is WeChat's permanent identifier, usually wxid_….
	ID string
	// Alias is the WeChat ID people choose and share. It may be empty.
	Alias string
	// Nickname is the name the person chose.
	Nickname string
	// Remark is the name the account's owner gave them. It's private: other
	// people on the server must never see it.
	Remark string
	// Avatar identifies the current picture, and changes when it does.
	Avatar string
}

// PublicName is what to call the contact in front of everyone on the server.
func (c *Contact) PublicName() string {
	for _, name := range []string{c.Nickname, c.Alias} {
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	return c.ID
}

// Group is a group chat.
type Group struct {
	ID      string
	Name    string
	Avatar  string
	OwnerID string
	Members []GroupMember
}

type GroupMember struct {
	ID string
	// Nickname is the member's name in this group, if they set one.
	Nickname string
}

// Kind is what a message holds.
type Kind string

const (
	KindText     Kind = "text"
	KindImage    Kind = "image"
	KindSticker  Kind = "sticker"
	KindVoice    Kind = "voice"
	KindVideo    Kind = "video"
	KindFile     Kind = "file"
	KindLink     Kind = "link"
	KindLocation Kind = "location"
	// KindNotice is a line WeChat itself puts in the chat.
	KindNotice Kind = "notice"
	// KindOther is anything the bridge can't show, such as a red packet.
	// Text says what it is.
	KindOther Kind = "other"
)

// HasMedia reports whether Client.Download applies.
func (k Kind) HasMedia() bool {
	switch k {
	case KindImage, KindSticker, KindVoice, KindVideo, KindFile:
		return true
	}
	return false
}

// Message is a message in a chat, in either direction.
type Message struct {
	// ID is WeChat's server ID, unique within the account.
	ID       string
	ChatID   string
	SenderID string
	Time     time.Time
	Kind     Kind
	// Text is the message itself, or a description for KindOther.
	Text string
	// ReplyTo is the ID of the quoted message, if any.
	ReplyTo string
	// QuotedText is the quoted message as WeChat sent it, for when the bridge
	// never saw the original.
	QuotedText string
	// MentionsMe is true if the message names the account's owner, or everyone.
	MentionsMe bool

	FileName string
	// Duration is set for voice and video, if WeChat says it.
	Duration time.Duration
	Link     *Link
	Location *Location

	// Ref is the backend's own handle for the message, for Download.
	Ref string
}

type Link struct {
	URL         string
	Title       string
	Description string
}

type Location struct {
	Latitude, Longitude float64
	Name                string
}

// File is downloaded media, in a format browsers can play.
type File struct {
	Data          []byte
	MIME          string
	Width, Height int
	// Duration is set if the backend knows it better than the message.
	Duration time.Duration
}

type OutgoingText struct {
	Text    string
	ReplyTo string
	// Mentions are the IDs of group members to notify.
	Mentions []string
}

type OutgoingMedia struct {
	Kind     Kind
	Data     []byte
	MIME     string
	FileName string
	Duration time.Duration
	Width    int
	Height   int
	// ReplyTo is left out for kinds that can't quote. Sent.Quoted tells.
	ReplyTo string
}

// Sent is a message WeChat accepted.
type Sent struct {
	ID   string
	Time time.Time
	// Quoted is true if a file went out with its ReplyTo.
	Quoted bool
}

// Event is one of the *Event types below, or *Message.
type Event interface{ event() }

func (*Message) event()         {}
func (*RecallEvent) event()     {}
func (*ReadEvent) event()       {}
func (*ContactEvent) event()    {}
func (*GroupEvent) event()      {}
func (*ConnectionEvent) event() {}

// RecallEvent says a message was taken back.
type RecallEvent struct {
	ChatID    string
	MessageID string
	SenderID  string
	Time      time.Time
}

// ReadEvent says the account's owner read a chat on another device.
type ReadEvent struct {
	ChatID string
	UpTo   time.Time
}

// ContactEvent says a contact's details changed.
type ContactEvent struct{ Contact *Contact }

// GroupEvent says a group's name, picture or members changed.
type GroupEvent struct{ GroupID string }

// ConnectionEvent reports the connection's state. Err is nil when connected,
// wraps ErrLoggedOut when a new login is needed, and is anything else while
// the client is reconnecting by itself.
type ConnectionEvent struct{ Err error }

// IsGroup reports whether a chat ID is a group.
func IsGroup(chatID string) bool {
	return strings.HasSuffix(chatID, "@chatroom") || strings.HasSuffix(chatID, "@im.chatroom")
}

// TeamID is WeChat itself. Lines that nobody sent come from it.
const TeamID = "weixin"

// IsOfficialAccount reports whether an ID is a company's or publisher's
// account, which mostly sends articles.
func IsOfficialAccount(id string) bool { return strings.HasPrefix(id, "gh_") }
