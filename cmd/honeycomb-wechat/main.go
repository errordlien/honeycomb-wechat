// honeycomb-wechat bridges WeChat to Matrix.
package main

import (
	"context"
	"os"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"

	"github.com/errordlien/honeycomb-wechat/pkg/connector"
)

// Filled in at build time with -ldflags -X.
var (
	Tag       = "unknown"
	Commit    = "unknown"
	BuildTime = "unknown"
)

func main() {
	wechat := &connector.Connector{}
	m := mxmain.BridgeMain{
		Name:        "honeycomb-wechat",
		Description: "A Matrix-WeChat puppeting bridge.",
		URL:         "https://github.com/errordlien/honeycomb-wechat",
		Version:     "0.0.1",
		Connector:   wechat,
	}
	m.PostInit = func() {
		if err := wechat.StartBackend(context.Background()); err != nil {
			m.Log.WithLevel(zerolog.FatalLevel).Err(err).Msg("Failed to start the connection to WeChat")
			os.Exit(20)
		}
	}
	m.InitVersion(Tag, Commit, BuildTime)
	m.Run()
}
