// Package slack is the phei driver for Slack. The app sends each person
// direct messages (its Messages tab): questions with buttons, a select menu
// or an "Answer…" button that opens a form, and run reports, all edited in
// place. Replies in a question's thread work too. Events arrive over
// Socket Mode, a WebSocket the plugin opens, so phei needs no public URL
// for Slack.
package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// api is the part of the Slack Web API phei uses.
type api struct {
	http *http.Client
	base string
	bot  string // xoxb- token
	app  string // xapp- token, for Socket Mode
}

// call posts body as JSON (or as a form, for read methods) with token and
// decodes the response into out; Slack reports errors as ok: false.
func (a *api) call(ctx context.Context, method, token string, body any, out any) error {
	var rd io.Reader
	ctype := "application/json; charset=utf-8"
	switch b := body.(type) {
	case nil:
	case url.Values:
		rd, ctype = strings.NewReader(b.Encode()), "application/x-www-form-urlencoded"
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+"/"+method, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", ctype)
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var status struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return fmt.Errorf("%s: %s: %s", method, resp.Status, bytes.TrimSpace(raw))
	}
	if !status.OK {
		return fmt.Errorf("%s: %s", method, status.Error)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// post sends a message; channel may be a user id (the app's DM with them).
func (a *api) post(ctx context.Context, channel, text string, blocks []any, threadTS string) (ch, ts string, err error) {
	body := map[string]any{"channel": channel, "text": text, "unfurl_links": false, "unfurl_media": false}
	if blocks != nil {
		body["blocks"] = blocks
	}
	if threadTS != "" {
		body["thread_ts"] = threadTS
	}
	var out struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	}
	err = a.call(ctx, "chat.postMessage", a.bot, body, &out)
	return out.Channel, out.TS, err
}

func (a *api) update(ctx context.Context, channel, ts, text string, blocks []any) error {
	return a.call(ctx, "chat.update", a.bot, map[string]any{"channel": channel, "ts": ts, "text": text, "blocks": blocks}, nil)
}

func (a *api) ephemeral(ctx context.Context, channel, user, text, threadTS string) error {
	body := map[string]any{"channel": channel, "user": user, "text": text}
	if threadTS != "" {
		body["thread_ts"] = threadTS
	}
	return a.call(ctx, "chat.postEphemeral", a.bot, body, nil)
}

func (a *api) openView(ctx context.Context, triggerID string, view any) error {
	return a.call(ctx, "views.open", a.bot, map[string]any{"trigger_id": triggerID, "view": view}, nil)
}

func (a *api) react(ctx context.Context, channel, ts, name string) error {
	return a.call(ctx, "reactions.add", a.bot, map[string]any{"channel": channel, "timestamp": ts, "name": name}, nil)
}

// message fetches one message of channel by its ts.
func (a *api) message(ctx context.Context, channel, ts string) (slackMessage, error) {
	var out struct {
		Messages []slackMessage `json:"messages"`
	}
	q := url.Values{"channel": {channel}, "latest": {ts}, "oldest": {ts}, "inclusive": {"true"}, "limit": {"1"}}
	if err := a.call(ctx, "conversations.history", a.bot, q, &out); err != nil {
		return slackMessage{}, err
	}
	if len(out.Messages) == 0 {
		return slackMessage{}, fmt.Errorf("conversations.history: no message %s", ts)
	}
	return out.Messages[0], nil
}

// connect asks for a Socket Mode WebSocket URL.
func (a *api) connect(ctx context.Context) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	err := a.call(ctx, "apps.connections.open", a.app, nil, &out)
	return out.URL, err
}

// slackMessage is a message as events and history carry it.
type slackMessage struct {
	Type        string          `json:"type"`
	Subtype     string          `json:"subtype,omitempty"`
	Channel     string          `json:"channel,omitempty"`
	ChannelType string          `json:"channel_type,omitempty"`
	User        string          `json:"user,omitempty"`
	BotID       string          `json:"bot_id,omitempty"`
	Text        string          `json:"text"`
	TS          string          `json:"ts"`
	ThreadTS    string          `json:"thread_ts,omitempty"`
	Blocks      json.RawMessage `json:"blocks,omitempty"`
}
