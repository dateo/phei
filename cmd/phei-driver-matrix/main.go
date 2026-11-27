// Command phei-driver-matrix is the phei plugin for Matrix; phei runs it
// from its plugin directory. Build it with -tags goolm for end-to-end
// encryption.
package main

import (
	"gitlab.autonubil.net/czeumer/phei/drivers/matrix"
	"gitlab.autonubil.net/czeumer/phei/pkg/sdk"
)

func main() { sdk.Serve(&matrix.Driver{}) }
