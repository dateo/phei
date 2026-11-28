// Command phei-driver-whatsapp is the phei plugin for WhatsApp, through the
// WhatsApp Business Cloud API; phei runs it from its plugin directory.
package main

import (
	"github.com/dateo/phei/drivers/whatsapp"
	"github.com/dateo/phei/pkg/sdk"
)

func main() { sdk.Serve(&whatsapp.Driver{}) }
