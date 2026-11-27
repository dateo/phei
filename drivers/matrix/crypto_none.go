//go:build !goolm || !cgo

package matrix

import (
	"context"
	"errors"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
)

// cryptoAvailable is false in builds without -tags goolm: mautrix's other
// Olm backend needs the C libolm, which phei does not want to require.
const cryptoAvailable = false

func setupCrypto(context.Context, *mautrix.Client, Config, func(context.Context, *event.Event)) (func() error, error) {
	return nil, errors.New("this build has no end-to-end encryption; build with -tags goolm")
}
