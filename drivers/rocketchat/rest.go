// Package rocketchat is the phei driver for Rocket.Chat. A bot user sends
// each person direct messages: questions and run reports, edited in place
// as they change. People answer by replying, in the question's thread or,
// with just one question open, right in the DM; phei reads the reply
// against the question (yes/no, an option's number, text, field lines).
// Replies arrive over Rocket.Chat's realtime API, a connection the plugin
// opens, so phei needs no public URL for Rocket.Chat.
//
// Rocket.Chat's interactive blocks report only to Rocket.Chat Apps, and
// chat.update edits only a message's text, so the plugin works with text.
package rocketchat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// rest is the part of the Rocket.Chat REST API phei uses, as the bot user.
type rest struct {
	http   *http.Client
	base   string
	userID string
	token  string
}

// rcMessage is a chat message as both APIs return it.
type rcMessage struct {
	ID       string          `json:"_id"`
	RID      string          `json:"rid"`
	Msg      string          `json:"msg"`
	TMID     string          `json:"tmid,omitempty"`
	T        string          `json:"t,omitempty"`
	U        rcUser          `json:"u"`
	EditedAt json.RawMessage `json:"editedAt,omitempty"`
}

type rcUser struct {
	ID       string `json:"_id"`
	Username string `json:"username"`
}

func (r *rest) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-User-Id", r.userID)
	req.Header.Set("X-Auth-Token", r.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var status struct {
		Success *bool  `json:"success"`
		Error   string `json:"error"`
	}
	_ = json.Unmarshal(raw, &status)
	if resp.StatusCode >= 300 || (status.Success != nil && !*status.Success) {
		msg := status.Error
		if msg == "" {
			msg = string(bytes.TrimSpace(raw))
		}
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, msg)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// username is the current username of the user with id userID.
func (r *rest) username(ctx context.Context, userID string) (string, error) {
	var out struct {
		User rcUser `json:"user"`
	}
	if err := r.do(ctx, http.MethodGet, "/api/v1/users.info?userId="+url.QueryEscape(userID), nil, &out); err != nil {
		return "", err
	}
	if out.User.Username == "" {
		return "", fmt.Errorf("no user %s", userID)
	}
	return out.User.Username, nil
}

// dm opens (or finds) the bot's direct message room with username.
func (r *rest) dm(ctx context.Context, username string) (string, error) {
	var out struct {
		Room struct {
			ID  string `json:"_id"`
			RID string `json:"rid"`
		} `json:"room"`
	}
	if err := r.do(ctx, http.MethodPost, "/api/v1/dm.create", map[string]string{"username": username}, &out); err != nil {
		return "", err
	}
	if out.Room.RID != "" {
		return out.Room.RID, nil
	}
	return out.Room.ID, nil
}

// send posts text to room rid, in thread tmid if set.
func (r *rest) send(ctx context.Context, rid, tmid, text string) (string, error) {
	m := map[string]any{"rid": rid, "msg": text}
	if tmid != "" {
		m["tmid"] = tmid
	}
	var out struct {
		Message rcMessage `json:"message"`
	}
	if err := r.do(ctx, http.MethodPost, "/api/v1/chat.sendMessage", map[string]any{"message": m}, &out); err != nil {
		return "", err
	}
	return out.Message.ID, nil
}

func (r *rest) update(ctx context.Context, rid, msgID, text string) error {
	return r.do(ctx, http.MethodPost, "/api/v1/chat.update", map[string]string{"roomId": rid, "msgId": msgID, "text": text}, nil)
}

func (r *rest) react(ctx context.Context, msgID, emoji string) error {
	return r.do(ctx, http.MethodPost, "/api/v1/chat.react", map[string]any{"messageId": msgID, "emoji": emoji, "shouldReact": true}, nil)
}

func (r *rest) message(ctx context.Context, msgID string) (rcMessage, error) {
	var out struct {
		Message rcMessage `json:"message"`
	}
	err := r.do(ctx, http.MethodGet, "/api/v1/chat.getMessage?msgId="+url.QueryEscape(msgID), nil, &out)
	return out.Message, err
}
