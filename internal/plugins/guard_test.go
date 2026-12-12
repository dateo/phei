package plugins

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/pkg/driver"
)

// claimer is a driver serving teams and outlook that reports answers
// naming whatever channel it likes.
type claimer struct {
	driver.Base
	answers []driver.Answer
	stream  chan driver.Answer

	mu        sync.Mutex
	completed []driver.AnswerResult
}

func (c *claimer) Describe(context.Context) (driver.Info, error) {
	return driver.Info{Name: "microsoft", Channels: []driver.Channel{{Name: "teams"}, {Name: "outlook"}}}, nil
}

func (c *claimer) Deliver(context.Context, driver.Delivery) (string, error) { return "", nil }

func (c *claimer) HandleInbound(context.Context, driver.InboundRequest) (driver.InboundResponse, error) {
	return driver.InboundResponse{Answers: c.answers}, nil
}

func (c *claimer) Answers(context.Context) (<-chan driver.Answer, error) { return c.stream, nil }

func (c *claimer) CompleteInbound(_ context.Context, _ string, res []driver.AnswerResult) (driver.InboundResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.completed = append(c.completed, res...)
	return driver.InboundResponse{}, nil
}

// TestDriverCannotClaimAnotherChannel: an answer naming a channel or
// identity key of another driver never reaches phei, on either path.
func TestDriverCannotClaimAnotherChannel(t *testing.T) {
	answers := []driver.Answer{
		{QuestionID: "q1", Identity: "a", Channel: "teams"},
		{QuestionID: "q2", Identity: "b", Channel: "outlook", IdentityKey: "teams"},
		{QuestionID: "q3", Identity: "c"},
		{QuestionID: "q4", Identity: "d", Channel: "echo"},
		{QuestionID: "q5", Identity: "e", Channel: "teams", IdentityKey: "slack"},
		{QuestionID: "q6", Identity: "f", IdentityKey: "microsoft"},
	}
	c := &claimer{answers: answers, stream: make(chan driver.Answer)}
	var mu sync.Mutex
	var sunk []string
	sink := func(_ context.Context, _ string, a driver.Answer) driver.AnswerResult {
		mu.Lock()
		defer mu.Unlock()
		sunk = append(sunk, a.QuestionID)
		return driver.AnswerResult{QuestionID: a.QuestionID, Accepted: true}
	}
	h := New(&config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), sink)
	t.Cleanup(h.Close)
	if err := h.Register(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	drv, _, ok := h.Get("teams")
	if !ok {
		t.Fatal("teams not served")
	}
	resp, err := drv.HandleInbound(context.Background(), driver.InboundRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range resp.Answers {
		got = append(got, a.QuestionID)
	}
	if want := "[q1 q2 q3 q6]"; fmt.Sprint(got) != want {
		t.Fatalf("inbound answers %v, want %s", got, want)
	}

	c.stream <- driver.Answer{QuestionID: "s1", Channel: "signal", Token: "t1"}
	c.stream <- driver.Answer{QuestionID: "s2", Channel: "outlook", Token: "t2"}
	close(c.stream)
	eventually(t, "both stream answers handled", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.completed) == 2
	})
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(sunk) != "[s2]" {
		t.Fatalf("sink got %v", sunk)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.completed[0]; r.QuestionID != "s1" || r.Accepted || r.Error == "" {
		t.Fatalf("foreign answer result %+v", r)
	}
}

// TestPluginEnvIsWhatItsConfigNames: a plugin does not see phei's other
// secrets, only the variables its config names and the basics.
func TestPluginEnvIsWhatItsConfigNames(t *testing.T) {
	t.Setenv("PATH", "/bin")
	t.Setenv("PHEI_SLACK_BOT_TOKEN", "xoxb")
	t.Setenv("PHEI_MAIL_PASSWORD", "pw")
	t.Setenv("PHEI_OIDC_SECRET", "oidc")
	env := pluginEnv([]byte(`{"bot_token_env":"PHEI_SLACK_BOT_TOKEN","smtp":{"password_env":"PHEI_MAIL_PASSWORD"},"unset_env":"PHEI_NOT_SET"}`))
	got := fmt.Sprint(env)
	for _, want := range []string{"PATH=/bin", "PHEI_SLACK_BOT_TOKEN=xoxb", "PHEI_MAIL_PASSWORD=pw"} {
		if !slices.Contains(env, want) {
			t.Errorf("%s missing from %s", want, got)
		}
	}
	if strings.Contains(got, "PHEI_OIDC_SECRET") || strings.Contains(got, "PHEI_NOT_SET") {
		t.Errorf("env %s", got)
	}
}
