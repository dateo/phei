package matrix

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"maunium.net/go/mautrix/id"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

func TestConfigure(t *testing.T) {
	t.Setenv("BOT_TOKEN", "secret")
	for _, tc := range []struct {
		name, cfg, err string
	}{
		{"token from env", `{"homeserver":"https://m.example/","user_id":"@phei:example.org","access_token_env":"BOT_TOKEN"}`, ""},
		{"password", `{"homeserver":"https://m.example","user_id":"@phei:example.org","password":"pw"}`, ""},
		{"no homeserver", `{"user_id":"@phei:example.org","access_token":"t"}`, "homeserver and user_id"},
		{"no credentials", `{"homeserver":"https://m.example","user_id":"@phei:example.org"}`, "access_token"},
		{"bad user id", `{"homeserver":"https://m.example","user_id":"phei","access_token":"t"}`, "user_id"},
		{"encryption without store", `{"homeserver":"https://m.example","user_id":"@phei:example.org","access_token":"t","encryption":{"pickle_key":"k"}}`, "store and pickle_key"},
		{"bad trust", `{"homeserver":"https://m.example","user_id":"@phei:example.org","access_token":"t","encryption":{"store":"x.db","pickle_key":"k","share_keys_with":"friends"}}`, "share_keys_with"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &Driver{}
			err := d.Configure(context.Background(), json.RawMessage(tc.cfg))
			switch {
			case tc.err == "" && err != nil:
				t.Fatal(err)
			case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
				t.Fatalf("want an error about %q, got %v", tc.err, err)
			}
		})
	}
	d := &Driver{}
	_ = d.Configure(context.Background(), json.RawMessage(`{"homeserver":"https://m.example/","user_id":"@phei:example.org","access_token_env":"BOT_TOKEN"}`))
	if d.cfg.AccessToken != "secret" || d.cfg.Homeserver != "https://m.example" || d.cfg.DeviceID != "PHEI" {
		t.Fatalf("config: %+v", d.cfg)
	}
}

func TestEncryptionMakesItSecure(t *testing.T) {
	d := &Driver{}
	info, _ := d.Describe(context.Background())
	if info.Name != "matrix" || info.Capabilities.Secure {
		t.Fatalf("unconfigured: %+v", info)
	}
	err := d.Configure(context.Background(), json.RawMessage(`{"homeserver":"https://m.example","user_id":"@phei:example.org","access_token":"t","encryption":{"store":"x.db","pickle_key":"k"}}`))
	if !cryptoAvailable {
		if err == nil || !strings.Contains(err.Error(), "-tags goolm") {
			t.Fatalf("a build without encryption must say how to get it: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if info, _ = d.Describe(context.Background()); !info.Capabilities.Secure {
		t.Fatal("with encryption the channel is secure")
	}
}

func TestRenderQuestion(t *testing.T) {
	m := render(driver.Delivery{
		Event: driver.EventAsk, QuestionID: "q_00ff", Kind: driver.KindChoice,
		Session: driver.Session{Agent: "claude-code"}, Text: "Which <env>?\n@room look",
		Options:   []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Prod & Co"}},
		AnswerURL: "https://phei.example/q/1?a=1&b=2", Default: json.RawMessage(`"stg"`),
	})
	for _, want := range []string{"claude-code asks:", "> Which <env>?", "1. Staging", "2. Prod & Co", "If nobody answers in time: Staging", "React with its number", "phei q_00ff"} {
		if !strings.Contains(m.body, want) {
			t.Errorf("body lacks %q:\n%s", want, m.body)
		}
	}
	for _, want := range []string{"Which &lt;env&gt;?", "<li>Prod &amp; Co</li>", `href="https://phei.example/q/1?a=1&amp;b=2"`, "<code>phei q_00ff</code>"} {
		if !strings.Contains(m.formatted, want) {
			t.Errorf("HTML lacks %q:\n%s", want, m.formatted)
		}
	}
	if strings.Contains(m.body, "@room") || strings.Contains(m.formatted, "@room") {
		t.Error("agent text can mention the whole room")
	}
	if strings.Contains(m.formatted, "<env>") {
		t.Error("agent text is not escaped")
	}
	if c := content(m); c["m.mentions"] == nil {
		t.Error("messages must carry empty m.mentions")
	}
}

func TestRenderForm(t *testing.T) {
	m := render(driver.Delivery{
		Event: driver.EventAsk, QuestionID: "q_1", Kind: driver.KindForm, Text: "Details",
		Schema: json.RawMessage(`{"type":"object","properties":{"env":{"type":"string","enum":["a","b"]},"n":{"type":"integer","title":"Count"}},"required":["n"]}`),
	})
	for _, want := range []string{"• env (one of a, b)", "• n Count (integer) required", "one field: value line per field"} {
		if !strings.Contains(m.body, want) {
			t.Errorf("body lacks %q:\n%s", want, m.body)
		}
	}
}

func TestOffered(t *testing.T) {
	if got := offered(driver.Delivery{Kind: driver.KindConfirm}); strings.Join(got, "") != "👍👎" {
		t.Errorf("confirm: %v", got)
	}
	many := make([]driver.Option, 11)
	if got := offered(driver.Delivery{Kind: driver.KindChoice, Options: many}); got != nil {
		t.Errorf("eleven options cannot be numbered with emoji: %v", got)
	}
	if got := offered(driver.Delivery{Kind: driver.KindChoice, Options: many[:3]}); len(got) != 3 || got[2] != "3️⃣" {
		t.Errorf("choice: %v", got)
	}
	if got := offered(driver.Delivery{Kind: driver.KindText}); got != nil {
		t.Errorf("text: %v", got)
	}
}

func TestReactionText(t *testing.T) {
	for key, want := range map[string]string{
		"👍": "yes", "👍️": "yes", "✅": "yes", "👎": "no", "❌": "no",
		"1️⃣": "1", "1⃣": "1", "🔟": "10", "🎉": "🎉",
	} {
		if got := reactionText(key); got != want {
			t.Errorf("%q: got %q, want %q", key, got, want)
		}
	}
	// What phei then makes of it.
	for key, want := range map[string]string{"👍": "true", "👎": "false"} {
		v, err := driver.ParseTextAnswer(driver.KindConfirm, nil, nil, reactionText(key))
		if err != nil || string(v) != want {
			t.Errorf("%q: %s %v", key, v, err)
		}
	}
	v, err := driver.ParseTextAnswer(driver.KindChoice, []driver.Option{{ID: "a"}, {ID: "b"}}, nil, reactionText("2️⃣"))
	if err != nil || string(v) != `"b"` {
		t.Errorf("2️⃣: %s %v", v, err)
	}
}

func TestRenderSettled(t *testing.T) {
	del := &driver.Delivery{Text: "Deploy?", Kind: driver.KindChoice, Options: []driver.Option{{ID: "p", Label: "Prod"}}}
	m := renderSettled(del, "q_9", driver.Close{Outcome: driver.OutcomeAnswered, AnsweredBy: "alice", AnsweredVia: "slack", Value: json.RawMessage(`"p"`)})
	if !strings.Contains(m.body, "✅ Answered by alice via slack: Prod") || !strings.Contains(m.formatted, "<strong>Prod</strong>") {
		t.Fatalf("settled: %+v", m)
	}
	m = renderSettled(nil, "q_9", driver.Close{Outcome: driver.OutcomeExpired, Value: json.RawMessage(`true`)})
	if !strings.Contains(m.body, "the default was used: Yes") || !strings.Contains(m.body, "phei q_9") {
		t.Fatalf("expired: %+v", m)
	}
}

func TestRefs(t *testing.T) {
	r := ref("!room:example.org", "$ev", "q_1")
	room, ev, item, err := parseRef(r)
	if err != nil || room != "!room:example.org" || ev != "$ev" || item != "q_1" {
		t.Fatalf("%q → %s %s %s %v", r, room, ev, item, err)
	}
	if _, _, _, err := parseRef("nope"); err == nil {
		t.Fatal("a bad ref parsed")
	}
}

func TestRunCommands(t *testing.T) {
	for text, want := range map[string][2]string{
		"!stop":                {driver.CommandStop, ""},
		" /STATUS ":            {driver.CommandStatus, ""},
		"also run the tests":   {driver.CommandPrompt, "also run the tests"},
		"stop doing that, pls": {driver.CommandPrompt, "stop doing that, pls"},
	} {
		if cmd, prompt := command(text); cmd != want[0] || prompt != want[1] {
			t.Errorf("%q: %s %q", text, cmd, prompt)
		}
	}
	for key, want := range map[string]string{
		reactStop: driver.CommandStop, "⏹": driver.CommandStop, "🛑": driver.CommandStop,
		reactStatus: driver.CommandStatus, "❓": driver.CommandStatus, "👍": "", "🎉": "",
	} {
		if got := reactionCommand(key); got != want {
			t.Errorf("%q: got %q, want %q", key, got, want)
		}
	}
}

func TestRunMessagesCarryTheirMarker(t *testing.T) {
	m := render(driver.Delivery{Event: driver.EventStart, RunID: "r_0a1b", Title: "Deploy", Session: driver.Session{Agent: "claude-code"}})
	if sub := itemMarker.FindStringSubmatch(m.body); sub == nil || sub[1] != "r_0a1b" {
		t.Fatalf("no run marker in %q", m.body)
	}
	q := render(driver.Delivery{Event: driver.EventAsk, QuestionID: "q_77", Text: "?"})
	if sub := itemMarker.FindStringSubmatch(q.body); sub == nil || sub[1] != "q_77" {
		t.Fatalf("no question marker in %q", q.body)
	}
}

// TestRunsAfterARestart: a plugin that restarted learns an active run again
// from its next update, and forgets it once it ends.
func TestRunsAfterARestart(t *testing.T) {
	d := &Driver{}
	if err := d.Configure(context.Background(), []byte(`{"homeserver":"http://x","user_id":"@phei:x","access_token":"t"}`)); err != nil {
		t.Fatal(err)
	}
	room := id.RoomID("!dm:x")
	if len(d.activeRuns(room)) != 0 {
		t.Fatal("runs before any update")
	}
	d.knowRun(room, "$run", "r_1")
	d.knowRun(room, "$run", "r_1")
	d.knowRun("!other:x", "$elsewhere", "r_2")
	if got := d.activeRuns(room); len(got) != 1 || got[0].runID != "r_1" || got[0].event != "$run" {
		t.Fatalf("active runs: %+v", got)
	}
	if kind, item := d.itemOf(context.Background(), room, "$run"); kind != "r" || item != "r_1" {
		t.Fatalf("itemOf: %s %s", kind, item)
	}
	d.mu.Lock()
	d.runByID["r_1"].ended = true
	d.mu.Unlock()
	if len(d.activeRuns(room)) != 0 {
		t.Fatal("an ended run is still active")
	}
}
