package signal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
)

// client talks to signal-cli's daemon in HTTP mode: JSON-RPC calls on
// /api/v1/rpc, and received messages as server-sent events on
// /api/v1/events.
type client struct {
	http    *http.Client // for calls
	stream  *http.Client // for the event stream, without a timeout
	base    string
	account string // empty: the daemon's only account
	id      atomic.Int64
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("signal-cli: %s (%d)", e.Message, e.Code) }

// call makes one JSON-RPC call; params gets the account added.
func (c *client) call(ctx context.Context, method string, params map[string]any, out any) error {
	if c.account != "" {
		params["account"] = c.account
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params, "id": c.id.Add(1)})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/v1/rpc", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("signal-cli %s: %s %s", method, resp.Status, strings.TrimSpace(string(b)))
	}
	var r struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return fmt.Errorf("signal-cli %s: %w", method, err)
	}
	if r.Error != nil {
		return r.Error
	}
	if out != nil && len(r.Result) > 0 {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

// send sends text to recipient and returns the message's timestamp, which
// identifies it from then on. With edit set, it replaces the message sent
// at that timestamp instead; quote quotes a message of quoteAuthor.
func (c *client) send(ctx context.Context, recipient, text string, edit, quote int64, quoteAuthor string) (int64, error) {
	p := map[string]any{"recipient": []string{recipient}, "message": text}
	if edit != 0 {
		p["editTimestamp"] = edit
	}
	if quote != 0 && quoteAuthor != "" {
		p["quoteTimestamp"], p["quoteAuthor"] = quote, quoteAuthor
	}
	var res struct {
		Timestamp int64 `json:"timestamp"`
	}
	if err := c.call(ctx, "send", p, &res); err != nil {
		return 0, err
	}
	if res.Timestamp == 0 {
		return 0, errors.New("signal-cli: send returned no timestamp")
	}
	return res.Timestamp, nil
}

func (c *client) react(ctx context.Context, recipient, emoji, author string, ts int64) error {
	return c.call(ctx, "sendReaction", map[string]any{
		"recipient": []string{recipient}, "emoji": emoji, "targetAuthor": author, "targetTimestamp": ts,
	}, nil)
}

// event is one received message as signal-cli reports it.
type event struct {
	Account  string    `json:"account"`
	Envelope *envelope `json:"envelope"`
}

type envelope struct {
	Source       string       `json:"source"`
	SourceNumber string       `json:"sourceNumber"`
	SourceUUID   string       `json:"sourceUuid"`
	SourceName   string       `json:"sourceName"`
	Timestamp    int64        `json:"timestamp"`
	DataMessage  *dataMessage `json:"dataMessage"`
}

type dataMessage struct {
	Timestamp int64     `json:"timestamp"`
	Message   *string   `json:"message"`
	Quote     *quote    `json:"quote"`
	Reaction  *reaction `json:"reaction"`
	GroupInfo any       `json:"groupInfo"`
}

type quote struct {
	ID           int64  `json:"id"`
	Author       string `json:"author"`
	AuthorNumber string `json:"authorNumber"`
	AuthorUUID   string `json:"authorUuid"`
	Text         string `json:"text"`
}

type reaction struct {
	Emoji               string `json:"emoji"`
	TargetAuthor        string `json:"targetAuthor"`
	TargetAuthorNumber  string `json:"targetAuthorNumber"`
	TargetAuthorUUID    string `json:"targetAuthorUuid"`
	TargetSentTimestamp int64  `json:"targetSentTimestamp"`
	IsRemove            bool   `json:"isRemove"`
}

// events follows the event stream until it ends, calling connected once
// it is up and handle for each received message. lastID resumes after an
// event seen before; it returns the last id seen.
func (c *client) events(ctx context.Context, lastID string, connected func(), handle func(event)) (string, error) {
	u := c.base + "/api/v1/events"
	if c.account != "" {
		u += "?account=" + url.QueryEscape(c.account)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return lastID, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		return lastID, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return lastID, fmt.Errorf("events: %s", resp.Status)
	}
	connected()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	var id, name string
	var data []string
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if len(data) > 0 && (name == "" || name == "receive") {
				var ev event
				if err := json.Unmarshal([]byte(strings.Join(data, "\n")), &ev); err == nil {
					handle(ev)
				}
			}
			if id != "" {
				lastID = id
			}
			id, name, data = "", "", nil
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			id = value
		case "event":
			name = value
		case "data":
			data = append(data, value)
		}
	}
	if err := sc.Err(); err != nil {
		return lastID, err
	}
	return lastID, io.EOF
}
