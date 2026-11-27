// Command phei-driver-mail is the phei plugin for e-mail (SMTP and IMAP);
// phei runs it from its plugin directory.
package main

import (
	"gitlab.autonubil.net/czeumer/phei/drivers/mail"
	"gitlab.autonubil.net/czeumer/phei/pkg/sdk"
)

func main() { sdk.Serve(&mail.Driver{}) }
