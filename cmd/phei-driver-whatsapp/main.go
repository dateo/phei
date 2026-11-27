// Command phei-driver-whatsapp is the phei plugin for WhatsApp, through the
// WhatsApp Business Cloud API; phei runs it from its plugin directory.
package main

import (
	"gitlab.autonubil.net/czeumer/phei/drivers/whatsapp"
	"gitlab.autonubil.net/czeumer/phei/pkg/sdk"
)

func main() { sdk.Serve(&whatsapp.Driver{}) }
