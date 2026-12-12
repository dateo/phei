package matrix

import (
	"context"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// TestPlainEventsInEncryptedRoomsAreIgnored: with encryption on, an
// unencrypted message in an encrypted room is not the person's.
func TestPlainEventsInEncryptedRoomsAreIgnored(t *testing.T) {
	ctx := context.Background()
	cli, err := mautrix.NewClient("http://127.0.0.1:1", "@phei:example.org", "t")
	if err != nil {
		t.Fatal(err)
	}
	cli.StateStore = mautrix.NewMemoryStateStore()
	room := id.RoomID("!dm:example.org")
	if err := cli.StateStore.SetEncryptionEvent(ctx, room, &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}); err != nil {
		t.Fatal(err)
	}
	d := &Driver{cli: cli, cfg: Config{Encryption: &Encryption{}}}
	plain := &event.Event{Type: event.EventMessage, RoomID: room, Sender: "@alice:example.org"}
	if !d.plainInEncrypted(ctx, plain) {
		t.Fatal("a plain message in an encrypted room counted")
	}
	decrypted := &event.Event{Type: event.EventMessage, RoomID: room, Mautrix: event.MautrixInfo{WasEncrypted: true}}
	if d.plainInEncrypted(ctx, decrypted) {
		t.Fatal("a decrypted message was ignored")
	}
	if d.plainInEncrypted(ctx, &event.Event{Type: event.EventMessage, RoomID: "!plain:example.org"}) {
		t.Fatal("a message in an unencrypted room was ignored")
	}
	d.cfg.Encryption = nil
	if d.plainInEncrypted(ctx, plain) {
		t.Fatal("ignored without encryption on")
	}
}
