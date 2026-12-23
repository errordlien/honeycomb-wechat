// Package connector is the bridgev2 network connector for WeChat.
package connector

import (
	"context"
	"fmt"

	up "go.mau.fi/util/configupgrade"
	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/errordlien/honeycomb-wechat/pkg/agentwechat"
	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

const loginFlowQR = "qr"

// Connector links bridgev2 to a WeChat backend.
type Connector struct {
	Bridge *bridgev2.Bridge
	Config Config
	// Backend is made by StartBackend, or set by tests.
	Backend wechat.Backend

	stop func()
}

var (
	_ bridgev2.NetworkConnector = (*Connector)(nil)
	_ bridgev2.StoppableNetwork = (*Connector)(nil)
)

func (c *Connector) Init(bridge *bridgev2.Bridge) { c.Bridge = bridge }

func (c *Connector) Start(ctx context.Context) error { return c.StartBackend(ctx) }

// StartBackend runs agent-wechat. The program calls it before the bridge
// starts, because bridgev2 reports itself as ready before it calls Start.
func (c *Connector) StartBackend(ctx context.Context) error {
	if c.Backend != nil {
		return nil
	}
	log := c.Bridge.Log.With().Str("component", "agent-wechat").Logger()
	backend, err := agentwechat.Start(ctx, log, c.Config.AgentWeChat)
	if err != nil {
		return err
	}
	c.Backend, c.stop = backend, backend.Stop
	return nil
}

func (c *Connector) Stop() {
	if c.stop != nil {
		c.stop()
	}
}

func (c *Connector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:      "WeChat",
		NetworkURL:       "https://www.wechat.com",
		NetworkID:        "wechat",
		BeeperBridgeType: "github.com/errordlien/honeycomb-wechat",
		DefaultPort:      29318,
	}
}

func (c *Connector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Message: func() any { return &MessageMetadata{} },
	}
}

// MessageMetadata is what the bridge remembers about a message.
type MessageMetadata struct {
	// CaptionID is the text that was sent straight after a file as its caption.
	CaptionID networkid.MessageID `json:"caption_id,omitempty"`
}

func (c *Connector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{
		Provisioning: bridgev2.ProvisioningCapabilities{
			ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{
				CreateDM:    true,
				ContactList: true,
			},
		},
	}
}

func (c *Connector) GetBridgeInfoVersion() (info, capabilities int) { return 1, 1 }

func (c *Connector) GetConfig() (example string, data any, upgrader up.Upgrader) {
	return exampleConfig, &c.Config, up.SimpleUpgrader(upgradeConfig)
}

func (c *Connector) LoadUserLogin(_ context.Context, login *bridgev2.UserLogin) error {
	wc, err := c.Backend.Open(string(login.ID))
	if err != nil {
		return fmt.Errorf("failed to open WeChat account: %w", err)
	}
	login.Client = newClient(c, login, wc)
	return nil
}

func (c *Connector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{{
		ID:          loginFlowQR,
		Name:        l10n.Unlocalized("QR code"),
		Description: l10n.Unlocalized("Scan a QR code with WeChat on your phone"),
	}}
}

func (c *Connector) CreateLogin(_ context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID != loginFlowQR {
		return nil, fmt.Errorf("unknown login flow %q", flowID)
	}
	return &qrLogin{connector: c, user: user}, nil
}

// ValidateUserID stops the bridge from making ghosts out of group IDs.
func (c *Connector) ValidateUserID(id networkid.UserID) bool {
	return id != "" && !wechat.IsGroup(string(id))
}
