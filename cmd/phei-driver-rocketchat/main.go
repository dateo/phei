// Command phei-driver-rocketchat is the phei plugin for Rocket.Chat; phei
// runs it from its plugin directory.
package main

import (
	"gitlab.autonubil.net/czeumer/phei/drivers/rocketchat"
	"gitlab.autonubil.net/czeumer/phei/pkg/sdk"
)

func main() { sdk.Serve(&rocketchat.Driver{}) }
