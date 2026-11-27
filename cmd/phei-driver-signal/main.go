// Command phei-driver-signal is the phei plugin for Signal, through
// signal-cli; phei runs it from its plugin directory.
package main

import (
	"gitlab.autonubil.net/czeumer/phei/drivers/signal"
	"gitlab.autonubil.net/czeumer/phei/pkg/sdk"
)

func main() { sdk.Serve(&signal.Driver{}) }
