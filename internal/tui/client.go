package tui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
)

// ErrUnauthorized means the server does not accept the token.
var ErrUnauthorized = errors.New("the server does not accept this token")

// Client talks to a phei server's inbox API with a user's token.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Phei-Client", "tui")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("%w: %s", ErrUnauthorized, e.Error)
		}
		return fmt.Errorf("%s", e.Error)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Me is the user the token belongs to.
type Me struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	QuestionMode string `json:"question_mode"`
}

// SetQuestionMode changes how the user's agents ask them.
func (c *Client) SetQuestionMode(ctx context.Context, mode string) error {
	return c.do(ctx, http.MethodPut, "/api/settings", map[string]string{"question_mode": mode}, nil)
}

func (c *Client) Me(ctx context.Context) (Me, error) {
	var me Me
	return me, c.do(ctx, http.MethodGet, "/api/me", nil, &me)
}

// Inbox is the user's open questions and recent work.
type Inbox struct {
	Questions []broker.QuestionView `json:"questions"`
	Runs      []broker.RunView      `json:"runs"`
}

func (c *Client) Inbox(ctx context.Context) (Inbox, error) {
	var in Inbox
	return in, c.do(ctx, http.MethodGet, "/api/inbox", nil, &in)
}

func (c *Client) Answer(ctx context.Context, id string, value json.RawMessage) (broker.QuestionView, error) {
	var q broker.QuestionView
	return q, c.do(ctx, http.MethodPost, "/api/questions/"+id+"/answer", map[string]any{"value": value}, &q)
}

// Events calls onEvent for every event of the user until ctx ends,
// reconnecting after errors, e.g. while the server restarts: after a
// second at first, then less often, up to every 30 seconds. onState
// reports whether the stream is up.
func (c *Client) Events(ctx context.Context, onEvent func(broker.Event), onState func(error)) {
	const first, most = time.Second, 30 * time.Second
	wait := first
	for ctx.Err() == nil {
		up := false
		err := c.stream(ctx, onEvent, func(err error) {
			up = up || err == nil
			onState(err)
		})
		if ctx.Err() != nil {
			return
		}
		onState(err)
		if up {
			wait = first
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(wait*2, most)
	}
}

func (c *Client) stream(ctx context.Context, onEvent func(broker.Event), onState func(error)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "text/event-stream")
	// The stream is long-lived: no client timeout.
	resp, err := (&http.Client{Transport: c.HTTP.Transport}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("events: %s", resp.Status)
	}
	onState(nil)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var ev broker.Event
		if json.Unmarshal([]byte(data), &ev) == nil {
			onEvent(ev)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}
