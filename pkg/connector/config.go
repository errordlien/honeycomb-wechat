package connector

import (
	_ "embed"

	up "go.mau.fi/util/configupgrade"

	"github.com/errordlien/honeycomb-wechat/pkg/agentwechat"
)

//go:embed example-config.yaml
var exampleConfig string

// Config is the network section of the bridge's config.
type Config struct {
	// OfficialAccounts bridges messages from companies and publishers too.
	OfficialAccounts bool `yaml:"official_accounts"`
	// InitialChats is how many recent chats get a room without waiting for a
	// new message.
	InitialChats int `yaml:"initial_chats"`
	// AgentWeChat is the program that talks to WeChat.
	AgentWeChat agentwechat.Config `yaml:"agent_wechat"`
}

func upgradeConfig(helper up.Helper) {
	helper.Copy(up.Bool, "official_accounts")
	helper.Copy(up.Int, "initial_chats")
	helper.Copy(up.Str, "agent_wechat", "binary")
	helper.Copy(up.Str, "agent_wechat", "data_dir")
	helper.Copy(up.Str, "agent_wechat", "listen")
	helper.Copy(up.Str, "agent_wechat", "computer_name")
}
