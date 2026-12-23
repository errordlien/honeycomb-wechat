// honeycomb-wechat bridges WeChat to Matrix.
package main

import (
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"

	"github.com/errordlien/honeycomb-wechat/pkg/connector"
	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

// Filled in at build time with -ldflags -X.
var (
	Tag       = "unknown"
	Commit    = "unknown"
	BuildTime = "unknown"
)

func main() {
	m := mxmain.BridgeMain{
		Name:        "honeycomb-wechat",
		Description: "A Matrix-WeChat puppeting bridge.",
		URL:         "https://github.com/errordlien/honeycomb-wechat",
		Version:     "0.0.1",
		Connector:   &connector.Connector{Backend: wechat.Unavailable{}},
	}
	m.InitVersion(Tag, Commit, BuildTime)
	m.Run()
}
