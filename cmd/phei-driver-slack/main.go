// Command phei-driver-slack is the phei plugin for Slack; phei runs it from
// its plugin directory.
package main

import (
	"github.com/dateo/phei/drivers/slack"
	"github.com/dateo/phei/pkg/sdk"
)

func main() { sdk.Serve(&slack.Driver{}) }
