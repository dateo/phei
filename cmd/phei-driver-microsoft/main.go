// Command phei-driver-microsoft is the phei plugin for Microsoft Teams and
// Outlook. phei runs it from its plugin directory; run by hand it makes the
// Teams app package:
//
//	phei-driver-microsoft manifest -app-id <bot app id> -o phei-teams.zip
package main

import (
	"fmt"
	"os"

	"gitlab.autonubil.net/czeumer/phei/drivers/microsoft"
	"gitlab.autonubil.net/czeumer/phei/pkg/sdk"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "manifest" {
		if err := microsoft.ManifestCommand(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "manifest:", err)
			os.Exit(1)
		}
		return
	}
	sdk.Serve(&microsoft.Driver{})
}
