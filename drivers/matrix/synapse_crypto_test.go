//go:build goolm && cgo

package matrix

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// newCryptoPerson is someone whose client encrypts, like Element.
func newCryptoPerson(t *testing.T, hs string, a account) (*person, *cryptohelper.CryptoHelper) {
	t.Helper()
	cli, err := mautrix.NewClient(hs, a.user, "")
	if err != nil {
		t.Fatal(err)
	}
	cli.StateStore = nil
	helper, err := cryptohelper.NewCryptoHelper(cli, []byte("alice's pickle key"), filepath.Join(t.TempDir(), "alice.db"))
	if err != nil {
		t.Fatal(err)
	}
	helper.LoginAs = &mautrix.ReqLogin{
		Type:       mautrix.AuthTypePassword,
		Identifier: mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: string(a.user)},
		Password:   a.password,
	}
	if err := helper.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	cli.Crypto = helper
	t.Cleanup(func() { _ = helper.Close() })
	return &person{cli: cli}, helper
}

func encryptedConfig(t *testing.T, hs string, bot account, store string) map[string]any {
	t.Helper()
	return map[string]any{
		"homeserver": hs, "user_id": string(bot.user), "password": bot.password,
		"encryption": map[string]any{"store": store, "pickle_key": "the bot's pickle key"},
	}
}

// TestSynapseEncryptedThroughPhei: with encryption on, the DM is encrypted,
// an encrypted reply answers, the channel counts as secure, and the bot
// set up cross-signing, so alice sees its device as verified by its owner.
func TestSynapseEncryptedThroughPhei(t *testing.T) {
	hs, secret := homeserver(t)
	bot, aliceAcc := register(t, hs, secret, "phei"), register(t, hs, secret, "alice")
	alice, aliceCrypto := newCryptoPerson(t, hs, aliceAcc)
	alice.start(t)

	store := filepath.Join(t.TempDir(), "matrix.db")
	b, info := startPhei(t, "goolm", encryptedConfig(t, hs, bot, store), aliceAcc.user)
	if !info.Capabilities.Secure {
		t.Fatalf("capabilities: %+v", info.Capabilities)
	}
	ctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude-code")
	q, err := b.Ask(ctx, "s1", broker.AskRequest{Prompt: "Rotate the keys?", Kind: driver.KindConfirm})
	if err != nil {
		t.Fatal(err)
	}
	qev := alice.wait(t, "question", isQuestion(q.ID))
	if !qev.Mautrix.WasEncrypted {
		t.Fatal("the question was not encrypted")
	}
	reply := alice.replyInThread(t, qev.RoomID, qev.ID, "yes")
	got, _ := b.Await(ctx, "s1", q.ID, 30*time.Second)
	if got.Status != broker.StatusAnswered || string(got.Answer.Value) != "true" || got.Answer.By != "alice" {
		t.Fatalf("question: %+v %+v", got, got.Answer)
	}
	alice.wait(t, "✅ on the reply", reactionOn(reply, "✅"))
	settled := alice.wait(t, "settled question", editOf(qev.ID, "✅ Answered by alice via matrix: Yes"))
	if !settled.Mautrix.WasEncrypted {
		t.Fatal("the edit was not encrypted")
	}

	if _, err := os.Stat(store + ".recovery-key"); err != nil {
		t.Fatalf("no recovery key kept: %v", err)
	}
	for _, f := range []string{store, store + "-wal", store + ".recovery-key"} {
		if st, err := os.Stat(f); err == nil && st.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v, want private", f, st.Mode().Perm())
		}
	}
	mach := aliceCrypto.Machine()
	eventually(t, "bot device cross-signed", func() bool {
		devices, err := mach.FetchKeys(ctx, []id.UserID{bot.user}, true)
		if err != nil {
			return false
		}
		for _, dev := range devices[bot.user] {
			if mach.ResolveTrust(dev) >= id.TrustStateCrossSignedTOFU {
				return true
			}
		}
		return false
	})
}

// TestSynapseEncryptedRestart: a plugin that restarts keeps its device and
// sync position, so a reply sent in the thread of a question asked before
// the restart still answers it: the plugin decrypts the thread's root to
// find the question.
func TestSynapseEncryptedRestart(t *testing.T) {
	hs, secret := homeserver(t)
	bot, aliceAcc := register(t, hs, secret, "phei"), register(t, hs, secret, "alice")
	alice, _ := newCryptoPerson(t, hs, aliceAcc)
	alice.start(t)
	raw, _ := json.Marshal(encryptedConfig(t, hs, bot, filepath.Join(t.TempDir(), "matrix.db")))

	first := &Driver{}
	if err := first.Configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	ctx1, stop := context.WithCancel(context.Background())
	ch1, _ := first.Answers(ctx1)
	del := driver.Delivery{
		Event: driver.EventAsk, QuestionID: "q_0123abcd", Kind: driver.KindConfirm, Text: "Restart the world?",
		Recipient: string(aliceAcc.user), Session: driver.Session{Agent: "claude-code"},
	}
	if _, err := first.Deliver(ctx1, del); err != nil {
		t.Fatal(err)
	}
	qev := alice.wait(t, "question", isQuestion(del.QuestionID))
	stop()
	for range ch1 { // until the first plugin let go of its store
	}

	second := &Driver{}
	if err := second.Configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	ctx2, stop2 := context.WithCancel(context.Background())
	defer stop2()
	ch2, _ := second.Answers(ctx2)
	alice.replyInThread(t, qev.RoomID, qev.ID, "no")
	select {
	case a := <-ch2:
		if a.QuestionID != del.QuestionID || a.Identity != string(aliceAcc.user) || a.Text != "no" {
			t.Fatalf("answer: %+v", a)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no answer after the restart")
	}
}

var _ = event.EventMessage
