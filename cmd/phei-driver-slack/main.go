// Command phei-driver-slack is the phei plugin for Slack; phei runs it from
// its plugin directory.
package main

import (
	"gitlab.autonubil.net/czeumer/phei/drivers/slack"
	"gitlab.autonubil.net/czeumer/phei/pkg/sdk"
)

func main() { sdk.Serve(&slack.Driver{}) }
