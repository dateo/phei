// Command phei-driver-signal is the phei plugin for Signal, through
// signal-cli; phei runs it from its plugin directory.
package main

import (
	"github.com/dateo/phei/drivers/signal"
	"github.com/dateo/phei/pkg/sdk"
)

func main() { sdk.Serve(&signal.Driver{}) }
