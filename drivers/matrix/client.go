package matrix

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// relation places a message in a thread and/or as a reply.
type relation struct{ thread, replyTo id.EventID }

func content(m msg) map[string]any {
	return map[string]any{
		"msgtype":        event.MsgText,
		"body":           m.body,
		"format":         event.FormatHTML,
		"formatted_body": m.formatted,
		// Nobody is mentioned: agents' text must not ping anyone.
		"m.mentions": map[string]any{},
	}
}

// send posts m to room, in a thread or as a reply if rel says so, and
// encrypts it if the room is encrypted and the bot can.
func send(ctx context.Context, cli *mautrix.Client, room id.RoomID, m msg, rel *relation) (id.EventID, error) {
	c := content(m)
	if rel != nil {
		r := map[string]any{}
		if rel.thread != "" {
			r["rel_type"] = event.RelThread
			r["event_id"] = rel.thread
			r["is_falling_back"] = rel.replyTo == ""
			reply := rel.replyTo
			if reply == "" {
				reply = rel.thread
			}
			r["m.in_reply_to"] = map[string]any{"event_id": reply}
		} else if rel.replyTo != "" {
			r["m.in_reply_to"] = map[string]any{"event_id": rel.replyTo}
		}
		if len(r) > 0 {
			c["m.relates_to"] = r
		}
	}
	resp, err := cli.SendMessageEvent(ctx, room, event.EventMessage, c)
	if err != nil {
		return "", err
	}
	return resp.EventID, nil
}

// edit replaces the text of the bot's message ev.
func edit(ctx context.Context, cli *mautrix.Client, room id.RoomID, ev id.EventID, m msg) error {
	c := content(m)
	c["body"] = "* " + m.body
	c["formatted_body"] = "* " + m.formatted
	c["m.new_content"] = content(m)
	c["m.relates_to"] = map[string]any{"rel_type": event.RelReplace, "event_id": ev}
	_, err := cli.SendMessageEvent(ctx, room, event.EventMessage, c)
	return err
}

// fetch gets one event, decrypted if need be.
func fetch(ctx context.Context, cli *mautrix.Client, room id.RoomID, ev id.EventID) (*event.Event, error) {
	e, err := cli.GetEvent(ctx, room, ev)
	if err != nil {
		return nil, err
	}
	_ = e.Content.ParseRaw(e.Type)
	if e.Type == event.EventEncrypted {
		if cli.Crypto == nil {
			return nil, errors.New("encrypted")
		}
		return cli.Crypto.Decrypt(ctx, e)
	}
	return e, nil
}

// room finds the bot's direct chat with user, or starts one: one where both
// are in (the person may still be invited) and whose encryption the bot
// can handle.
func (d *Driver) room(ctx context.Context, cli *mautrix.Client, user id.UserID) (id.RoomID, error) {
	d.mu.Lock()
	room := d.rooms[user]
	d.mu.Unlock()
	if room != "" {
		return room, nil
	}
	d.roomMu.Lock()
	defer d.roomMu.Unlock()
	d.mu.Lock()
	room = d.rooms[user]
	d.mu.Unlock()
	if room != "" {
		return room, nil
	}

	var direct event.DirectChatsEventContent
	if err := cli.GetAccountData(ctx, event.AccountDataDirectChats.Type, &direct); err != nil && !errors.Is(err, mautrix.MNotFound) {
		return "", fmt.Errorf("matrix: read m.direct: %w", err)
	}
	rooms := direct[user]
	for i := len(rooms) - 1; i >= 0; i-- { // newest first
		if d.usable(ctx, cli, rooms[i], user) {
			room = rooms[i]
			break
		}
	}
	if room == "" {
		var err error
		if room, err = d.create(ctx, cli, user); err != nil {
			return "", fmt.Errorf("matrix: start a DM with %s: %w", user, err)
		}
	}
	d.mu.Lock()
	d.rooms[user], d.dms[room] = room, true
	d.mu.Unlock()
	return room, nil
}

// usable reports whether room works as the DM with user, loading its
// members and encryption into the state store on the way.
func (d *Driver) usable(ctx context.Context, cli *mautrix.Client, room id.RoomID, user id.UserID) bool {
	members, err := cli.Members(ctx, room)
	if err != nil {
		return false // the bot is not in it any more
	}
	in := map[id.UserID]event.Membership{}
	for _, ev := range members.Chunk {
		if m := ev.Content.AsMember(); m != nil && ev.StateKey != nil {
			in[id.UserID(*ev.StateKey)] = m.Membership
		}
	}
	if in[cli.UserID] != event.MembershipJoin || !slices.Contains([]event.Membership{event.MembershipJoin, event.MembershipInvite}, in[user]) {
		return false
	}
	var enc event.EncryptionEventContent
	encrypted := cli.StateEvent(ctx, room, event.StateEncryption, "", &enc) == nil && enc.Algorithm != ""
	return !encrypted || cli.Crypto != nil
}

func (d *Driver) create(ctx context.Context, cli *mautrix.Client, user id.UserID) (id.RoomID, error) {
	req := &mautrix.ReqCreateRoom{
		Preset:   "trusted_private_chat",
		IsDirect: true,
		Invite:   []id.UserID{user},
	}
	enc := &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}
	if cli.Crypto != nil {
		req.InitialState = []*event.Event{{Type: event.StateEncryption, Content: event.Content{Parsed: enc}}}
	}
	resp, err := cli.CreateRoom(ctx, req)
	if err != nil {
		return "", err
	}
	// Until /sync brings the new room's state, the store must know it,
	// or the first message would go out unencrypted.
	st := cli.StateStore
	_ = st.SetMembership(ctx, resp.RoomID, cli.UserID, event.MembershipJoin)
	_ = st.SetMembership(ctx, resp.RoomID, user, event.MembershipInvite)
	if cli.Crypto != nil {
		if err := st.SetEncryptionEvent(ctx, resp.RoomID, enc); err != nil {
			return "", err
		}
	}
	if err := addDirect(ctx, cli, user, resp.RoomID); err != nil {
		logf("could not note the DM with %s: %v", user, err)
	}
	return resp.RoomID, nil
}

// addDirect records room as a DM with user in the bot's m.direct.
func addDirect(ctx context.Context, cli *mautrix.Client, user id.UserID, room id.RoomID) error {
	direct := event.DirectChatsEventContent{}
	if err := cli.GetAccountData(ctx, event.AccountDataDirectChats.Type, &direct); err != nil && !errors.Is(err, mautrix.MNotFound) {
		return err
	}
	if slices.Contains(direct[user], room) {
		return nil
	}
	direct[user] = append(direct[user], room)
	return cli.SetAccountData(ctx, event.AccountDataDirectChats.Type, direct)
}
