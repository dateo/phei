//go:build goolm && cgo

package matrix

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	_ "go.mau.fi/util/dbutil/litestream" // the SQLite driver of the crypto store
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const cryptoAvailable = true

// setupCrypto gives cli end-to-end encryption: an Olm machine on the SQLite
// store, which also keeps the room state and the sync position, and a
// device verified by the bot's own cross-signing keys where it can be.
func setupCrypto(ctx context.Context, cli *mautrix.Client, c Config, undecryptable func(context.Context, *event.Event)) (func() error, error) {
	e := c.Encryption
	// The store holds the bot's keys: only phei's user may read it. SQLite
	// gives its -wal and -shm files the same permissions.
	f, err := os.OpenFile(e.Store, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	_ = f.Close()
	if err := os.Chmod(e.Store, 0o600); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	helper, err := cryptohelper.NewCryptoHelper(cli, []byte(e.PickleKey), e.Store)
	if err != nil {
		return nil, err
	}
	if c.AccessToken == "" {
		// The helper logs in, reusing the device it keeps in the store.
		helper.LoginAs = &mautrix.ReqLogin{
			Type:                     mautrix.AuthTypePassword,
			Identifier:               mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: c.UserID},
			Password:                 c.Password,
			InitialDeviceDisplayName: c.DeviceName,
		}
	} else {
		who, err := cli.Whoami(ctx)
		if err != nil {
			return nil, fmt.Errorf("whoami: %w", err)
		}
		cli.DeviceID = who.DeviceID
	}
	helper.DecryptErrorCallback = func(evt *event.Event, err error) {
		logf("could not decrypt %s from %s in %s: %v", evt.ID, evt.Sender, evt.RoomID, err)
		undecryptable(context.Background(), evt)
	}
	if err := helper.Init(ctx); err != nil {
		_ = helper.Close()
		return nil, err
	}
	cli.Crypto = helper
	mach := helper.Machine()
	if e.ShareKeysWith == "cross-signed" {
		mach.SendKeysMinTrust = id.TrustStateCrossSignedTOFU
		mach.ShareKeysMinTrust = id.TrustStateCrossSignedTOFU
	} else {
		mach.SendKeysMinTrust = id.TrustStateUnset
		mach.ShareKeysMinTrust = id.TrustStateUnset
	}
	if err := crossSign(ctx, mach, c); err != nil {
		// Encryption works without it; people just see an unverified device.
		logf("the bot's device is not verified: %v", err)
	}
	return helper.Close, nil
}

func recoveryFile(c Config) string { return c.Encryption.Store + ".recovery-key" }

// crossSign verifies the bot's device with its own cross-signing keys,
// setting them up first if the account has none.
func crossSign(ctx context.Context, mach *crypto.OlmMachine, c Config) error {
	hasKeys, verified, err := mach.GetOwnVerificationStatus(ctx)
	if err != nil {
		return err
	}
	if verified {
		return nil
	}
	key := c.Encryption.RecoveryKey
	if key == "" {
		if b, err := os.ReadFile(recoveryFile(c)); err == nil {
			key = strings.TrimSpace(string(b))
		}
	}
	if hasKeys {
		if key == "" {
			return errors.New("the account has cross-signing keys: set encryption.recovery_key to let the bot use them")
		}
		return mach.VerifyWithRecoveryKey(ctx, key)
	}
	var uia mautrix.UIACallback
	if c.Password != "" {
		uia = func(r *mautrix.RespUserInteractive) any {
			return &mautrix.ReqUIAuthLogin{
				BaseAuthData: mautrix.BaseAuthData{Type: mautrix.AuthTypePassword, Session: r.Session},
				User:         c.UserID,
				Password:     c.Password,
			}
		}
	}
	key, _, err = mach.GenerateAndUploadCrossSigningKeys(ctx, uia, "")
	if err != nil {
		if c.Password == "" {
			return fmt.Errorf("setting up cross-signing (the homeserver may want the bot's password): %w", err)
		}
		return fmt.Errorf("setting up cross-signing: %w", err)
	}
	if err := os.WriteFile(recoveryFile(c), []byte(key+"\n"), 0o600); err != nil {
		return fmt.Errorf("keeping the recovery key: %w", err)
	}
	logf("set up cross-signing for %s; its recovery key is in %s", c.UserID, recoveryFile(c))
	if err := mach.SignOwnDevice(ctx, mach.OwnIdentity()); err != nil {
		return err
	}
	return mach.SignOwnMasterKey(ctx)
}
