package connector

import (
	_ "embed"

	up "go.mau.fi/util/configupgrade"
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
}

func upgradeConfig(helper up.Helper) {
	helper.Copy(up.Bool, "official_accounts")
	helper.Copy(up.Int, "initial_chats")
}
