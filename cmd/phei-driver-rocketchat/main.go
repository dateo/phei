// Command phei-driver-rocketchat is the phei plugin for Rocket.Chat; phei
// runs it from its plugin directory.
package main

import (
	"github.com/dateo/phei/drivers/rocketchat"
	"github.com/dateo/phei/pkg/sdk"
)

func main() { sdk.Serve(&rocketchat.Driver{}) }
