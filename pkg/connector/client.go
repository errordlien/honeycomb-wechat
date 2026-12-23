package connector

import (
	"context"
	"errors"
	"slices"
	"sync"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

const errLoggedOut status.BridgeStateErrorCode = "wechat-logged-out"

func init() {
	status.BridgeStateHumanErrors.Update(status.BridgeStateErrorMap{
		errLoggedOut: "WeChat ended this session. Log in again with a QR code.",
	})
}

// Client is one person's WeChat account on the bridge.
type Client struct {
	connector *Connector
	login     *bridgev2.UserLogin
	wechat    wechat.Client

	mu       sync.Mutex
	loggedIn bool
}

var (
	_ bridgev2.NetworkAPI                    = (*Client)(nil)
	_ bridgev2.BackfillingNetworkAPI         = (*Client)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI   = (*Client)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*Client)(nil)
	_ bridgev2.TypingHandlingNetworkAPI      = (*Client)(nil)
	_ bridgev2.IdentifierResolvingNetworkAPI = (*Client)(nil)
	_ bridgev2.ContactListingNetworkAPI      = (*Client)(nil)
)

func newClient(c *Connector, login *bridgev2.UserLogin, wc wechat.Client) *Client {
	return &Client{
		connector: c,
		login:     login,
		wechat:    wc,
		loggedIn:  true,
	}
}

func (c *Client) Connect(ctx context.Context) {
	c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
	c.wechat.Connect(ctx, c.handleEvent)
}

func (c *Client) Disconnect() { c.wechat.Disconnect() }

func (c *Client) IsLoggedIn() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loggedIn
}

func (c *Client) setLoggedIn(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loggedIn = v
}

func (c *Client) LogoutRemote(ctx context.Context) {
	if err := c.wechat.Logout(ctx); err != nil {
		c.login.Log.Err(err).Msg("Failed to log out of WeChat")
	}
	c.setLoggedIn(false)
	c.wechat.Disconnect()
}

func (c *Client) IsThisUser(_ context.Context, userID networkid.UserID) bool {
	return userID == networkid.UserID(c.login.ID)
}

// handleConnection reports the connection's state to the user.
func (c *Client) handleConnection(err error) {
	switch {
	case err == nil:
		c.setLoggedIn(true)
		c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		// Not in the background: a live message bridged first would hide the
		// ones missed before it.
		c.catchUp()
	case errors.Is(err, wechat.ErrLoggedOut):
		c.setLoggedIn(false)
		c.login.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      errLoggedOut,
			UserAction: status.UserActionRelogin,
		})
	default:
		c.login.Log.Warn().Err(err).Msg("Disconnected from WeChat")
		c.login.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Message:    err.Error(),
		})
	}
}

// catchUp fetches what arrived while the bridge wasn't connected, and makes
// rooms for the most recent chats.
func (c *Client) catchUp() {
	ctx := c.login.Log.WithContext(c.connector.Bridge.BackgroundCtx)
	chats, err := c.wechat.Chats(ctx)
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to list WeChat chats to catch up")
		return
	}
	rooms := 0
	for _, chat := range chats {
		if c.ignoreChat(chat.ID) {
			continue
		}
		rooms++
		c.login.QueueRemoteEvent(&simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type:         bridgev2.RemoteEventChatResync,
				PortalKey:    c.portalKey(chat.ID),
				CreatePortal: rooms <= c.connector.Config.InitialChats,
			},
			GetChatInfoFunc: c.GetChatInfo,
			CheckNeedsBackfillFunc: func(_ context.Context, latest *database.Message) (bool, error) {
				// Equal times count: two messages can share a second. Known
				// messages are dropped by ID.
				return latest == nil || !chat.LastMessage.Before(latest.Timestamp), nil
			},
		})
	}
}

// portalKey gives every account its own room for each chat, groups included:
// nothing guarantees that two accounts see the same message IDs in a group.
func (c *Client) portalKey(chatID string) networkid.PortalKey {
	return networkid.PortalKey{ID: networkid.PortalID(chatID), Receiver: c.login.ID}
}

// sender leaves SenderLogin empty. Setting it for someone else on the same
// server would bring their Matrix account into this person's own copy of a
// chat.
func (c *Client) sender(userID string) bridgev2.EventSender {
	return bridgev2.EventSender{
		IsFromMe: userID == string(c.login.ID),
		Sender:   networkid.UserID(userID),
	}
}

func (c *Client) handleEvent(evt wechat.Event) {
	switch evt := evt.(type) {
	case *wechat.Message:
		if c.ignoreChat(evt.ChatID) {
			return
		}
		c.login.QueueRemoteEvent(&simplevent.Message[*wechat.Message]{
			EventMeta: simplevent.EventMeta{
				Type:         bridgev2.RemoteEventMessage,
				PortalKey:    c.portalKey(evt.ChatID),
				Sender:       c.sender(evt.SenderID),
				CreatePortal: evt.Kind != wechat.KindNotice,
				Timestamp:    evt.Time,
			},
			ID:                 networkid.MessageID(evt.ID),
			Data:               evt,
			ConvertMessageFunc: c.convertLive,
		})
	case *wechat.RecallEvent:
		c.login.QueueRemoteEvent(&simplevent.MessageRemove{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventMessageRemove,
				PortalKey: c.portalKey(evt.ChatID),
				Sender:    c.sender(evt.SenderID),
				Timestamp: evt.Time,
			},
			TargetMessage: networkid.MessageID(evt.MessageID),
		})
	case *wechat.ReadEvent:
		c.login.QueueRemoteEvent(&simplevent.Receipt{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventReadReceipt,
				PortalKey: c.portalKey(evt.ChatID),
				Sender:    c.sender(string(c.login.ID)),
				Timestamp: evt.UpTo,
			},
			ReadUpTo: evt.UpTo,
		})
	case *wechat.GroupEvent:
		c.login.QueueRemoteEvent(&simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type:         bridgev2.RemoteEventChatResync,
				PortalKey:    c.portalKey(evt.GroupID),
				OnlyExisting: true,
			},
			GetChatInfoFunc: c.GetChatInfo,
		})
	case *wechat.ContactEvent:
		c.updateContact(evt.Contact)
	case *wechat.ConnectionEvent:
		c.handleConnection(evt.Err)
	}
}

func (c *Client) ignoreChat(chatID string) bool {
	return wechat.IsOfficialAccount(chatID) && !c.connector.Config.OfficialAccounts
}

func (c *Client) updateContact(contact *wechat.Contact) {
	ctx := c.login.Log.WithContext(c.connector.Bridge.BackgroundCtx)
	ghost, err := c.connector.Bridge.GetExistingGhostByID(ctx, networkid.UserID(contact.ID))
	if err != nil {
		c.login.Log.Err(err).Str("contact_id", contact.ID).Msg("Failed to load changed contact")
	} else if ghost != nil {
		ghost.UpdateInfo(ctx, c.userInfo(contact))
	}
	c.login.QueueRemoteEvent(&simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatInfoChange,
			PortalKey:    c.portalKey(contact.ID),
			OnlyExisting: true,
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: &bridgev2.ChatInfo{Name: roomName(contact)}},
	})
}

func (c *Client) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	contact, err := c.wechat.Contact(ctx, string(ghost.ID))
	if err != nil {
		return nil, err
	}
	return c.userInfo(contact), nil
}

// roomName is the name of a one-to-one room. A private remark goes here and
// not on the contact's profile, because everyone on the server shares that.
func roomName(contact *wechat.Contact) *string {
	if contact.Remark == "" {
		return bridgev2.DefaultChatName
	}
	return &contact.Remark
}

func (c *Client) userInfo(contact *wechat.Contact) *bridgev2.UserInfo {
	name := contact.PublicName()
	isBot := wechat.IsOfficialAccount(contact.ID)
	info := &bridgev2.UserInfo{Name: &name, IsBot: &isBot, Avatar: c.avatar(contact.Avatar)}
	if contact.Alias != "" {
		info.Identifiers = []string{"wechat:" + contact.Alias}
	}
	return info
}

func (c *Client) avatar(ref string) *bridgev2.Avatar {
	if ref == "" {
		return nil
	}
	return &bridgev2.Avatar{
		ID:  networkid.AvatarID(ref),
		Get: func(ctx context.Context) ([]byte, error) { return c.wechat.Avatar(ctx, ref) },
	}
}

func (c *Client) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	chatID := string(portal.ID)
	if !wechat.IsGroup(chatID) {
		contact, err := c.wechat.Contact(ctx, chatID)
		if err != nil {
			return nil, err
		}
		return c.dmInfo(contact), nil
	}
	group, err := c.wechat.Group(ctx, chatID)
	if err != nil {
		return nil, err
	}
	// Everyone missing from a full list is taken out of the room, so a list
	// that hasn't loaded, or is for a group the person has left, isn't one.
	complete := slices.ContainsFunc(group.Members, func(m wechat.GroupMember) bool { return m.ID == string(c.login.ID) })
	members := &bridgev2.ChatMemberList{
		IsFull:           complete,
		TotalMemberCount: len(group.Members),
		MemberMap:        make(bridgev2.ChatMemberMap, len(group.Members)),
	}
	for _, m := range group.Members {
		level := 0
		if m.ID == group.OwnerID {
			level = 50
		}
		member := bridgev2.ChatMember{
			EventSender: c.sender(m.ID),
			Membership:  event.MembershipJoin,
			PowerLevel:  &level,
		}
		if m.Nickname != "" {
			member.Nickname = &m.Nickname
		}
		members.MemberMap[networkid.UserID(m.ID)] = member
	}
	kind := database.RoomTypeDefault
	return &bridgev2.ChatInfo{
		Name:        &group.Name,
		Avatar:      c.avatar(group.Avatar),
		Members:     members,
		Type:        &kind,
		CanBackfill: true,
	}, nil
}

func (c *Client) dmInfo(contact *wechat.Contact) *bridgev2.ChatInfo {
	userID := contact.ID
	kind := database.RoomTypeDM
	self := string(c.login.ID)
	return &bridgev2.ChatInfo{
		Name: roomName(contact),
		Members: &bridgev2.ChatMemberList{
			IsFull:           true,
			OtherUserID:      networkid.UserID(userID),
			TotalMemberCount: 2,
			MemberMap: bridgev2.ChatMemberMap{
				networkid.UserID(self):   {EventSender: c.sender(self), Membership: event.MembershipJoin},
				networkid.UserID(userID): {EventSender: c.sender(userID), Membership: event.MembershipJoin},
			},
		},
		Type:        &kind,
		CanBackfill: true,
	}
}

func (c *Client) GetContactList(ctx context.Context) ([]*bridgev2.ResolveIdentifierResponse, error) {
	contacts, err := c.wechat.Contacts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*bridgev2.ResolveIdentifierResponse, 0, len(contacts))
	for _, contact := range contacts {
		if wechat.IsGroup(contact.ID) || c.ignoreChat(contact.ID) {
			continue
		}
		out = append(out, c.resolved(contact))
	}
	return out, nil
}

// ResolveIdentifier finds an existing contact by ID, WeChat ID or exact name.
// It never searches WeChat for strangers.
func (c *Client) ResolveIdentifier(ctx context.Context, identifier string, _ bool) (*bridgev2.ResolveIdentifierResponse, error) {
	contacts, err := c.wechat.Contacts(ctx)
	if err != nil {
		return nil, err
	}
	var byName []*wechat.Contact
	for _, contact := range contacts {
		if wechat.IsGroup(contact.ID) {
			continue
		}
		isID := contact.ID == identifier || (contact.Alias != "" && contact.Alias == identifier)
		if !isID && contact.Remark != identifier && contact.Nickname != identifier {
			continue
		} else if c.ignoreChat(contact.ID) {
			return nil, errors.New("this bridge has official accounts turned off")
		} else if isID {
			return c.resolved(contact), nil
		} else {
			byName = append(byName, contact)
		}
	}
	if len(byName) > 1 {
		return nil, errors.New("more than one of your WeChat contacts has that name; use their WeChat ID")
	} else if len(byName) == 0 {
		return nil, errors.New("that isn't one of your WeChat contacts; add them in WeChat first")
	}
	return c.resolved(byName[0]), nil
}

func (c *Client) resolved(contact *wechat.Contact) *bridgev2.ResolveIdentifierResponse {
	return &bridgev2.ResolveIdentifierResponse{
		UserID:   networkid.UserID(contact.ID),
		UserInfo: c.userInfo(contact),
		Chat: &bridgev2.CreateChatResponse{
			PortalKey:  c.portalKey(contact.ID),
			PortalInfo: c.dmInfo(contact),
		},
	}
}
