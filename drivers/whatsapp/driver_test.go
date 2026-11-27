package whatsapp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

var session = driver.Session{ID: "s1", Agent: "claude-code", Principal: "alice"}

func ask(id, kind string, opts ...driver.Option) driver.Delivery {
	return driver.Delivery{
		Event: driver.EventAsk, QuestionID: id, Session: session, Recipient: "+49 151 11111111", Channel: "whatsapp",
		Text: "Which environment?", Kind: kind, Options: opts, AnswerURL: "https://phei.example.com/q/" + id,
	}
}

var envs = []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}}

func TestConfigure(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	if d.cfg.Template.Language != "en" || d.api.url != f.srv.URL+"/v23.0/"+phoneID+"/messages" {
		t.Fatalf("defaults: %+v %s", d.cfg.Template, d.api.url)
	}
	for _, bad := range []string{`{}`, `{"phone_number_id": "1", "access_token": "t", "app_secret": "s"}`,
		`{"phone_number_id": "1", "access_token": "t", "app_secret": "s", "verify_token": "v", "template": {}}`} {
		if err := (&Driver{}).Configure(context.Background(), json.RawMessage(bad)); err == nil {
			t.Errorf("took %s", bad)
		}
	}
}

func TestQuestionMessages(t *testing.T) {
	m := questionMessage(alice, ask("q_1", driver.KindConfirm))
	if get(m, "type") != "interactive" || get(m, "interactive", "type") != "button" || get(m, "interactive", "footer", "text") != "phei q_1" {
		t.Fatalf("confirm: %v", m)
	}
	bs := get(m, "interactive", "action", "buttons").([]any)
	if len(bs) != 2 || get(bs[0].(map[string]any), "reply", "id") != "phei|q_1|y" || get(bs[1].(map[string]any), "reply", "title") != "No" {
		t.Fatalf("buttons: %v", bs)
	}
	if body := get(m, "interactive", "body", "text").(string); !strings.Contains(body, "❓ claude-code asks:\nWhich environment?") || !strings.Contains(body, "Answer in phei: https://phei.example.com/q/q_1") {
		t.Fatalf("body %q", body)
	}

	m = questionMessage(alice, ask("q_2", driver.KindChoice, envs...))
	if bs := get(m, "interactive", "action", "buttons").([]any); len(bs) != 2 || get(bs[1].(map[string]any), "reply", "id") != "phei|q_2|c|prod" {
		t.Fatalf("choice as buttons: %v", m)
	}
	long := append(envs, driver.Option{ID: "dr", Label: "The disaster recovery site in Frankfurt"})
	m = questionMessage(alice, ask("q_3", driver.KindChoice, long...))
	rows := get(m, "interactive", "action", "sections").([]any)[0].(map[string]any)["rows"].([]any)
	if get(m, "interactive", "type") != "list" || len(rows) != 3 || utf8.RuneCountInString(rows[2].(map[string]any)["title"].(string)) > rowTitleMax ||
		rows[2].(map[string]any)["description"] != "The disaster recovery site in Frankfurt" || rows[0].(map[string]any)["description"] != nil {
		t.Fatalf("choice as a list: %v", rows)
	}
	var many []driver.Option
	for i := range 12 {
		many = append(many, driver.Option{ID: string(rune('a' + i)), Label: "Option " + string(rune('A'+i))})
	}
	m = questionMessage(alice, ask("q_4", driver.KindChoice, many...))
	if b := get(m, "text", "body").(string); get(m, "type") != "text" || !strings.Contains(b, "12. Option L\nReply with a number.") || !strings.HasSuffix(b, "\nphei q_4") {
		t.Fatalf("choice as text: %v", m)
	}

	q := ask("q_5", driver.KindConfirm)
	q.Text = strings.Repeat("very long question ", 200)
	m = questionMessage(alice, q)
	if body := get(m, "interactive", "body", "text").(string); utf8.RuneCountInString(body) > bodyMax || !strings.HasSuffix(body, "Answer in phei: https://phei.example.com/q/q_5") {
		t.Fatalf("a long question must be clipped, keeping the link: %d %q", utf8.RuneCountInString(body), body[len(body)-80:])
	}

	for id, want := range map[string]string{"phei|q_1|y": "true", "phei|q_1|n": "false", "phei|q_1|c|prod": `"prod"`, "phei|q_1|c|a|b": `"a|b"`} {
		if qid, v, ok := parseButtonID(id); !ok || qid != "q_1" || string(v) != want {
			t.Errorf("%s: %s %s %v", id, qid, v, ok)
		}
	}
	for _, bad := range []string{"", "phei|q_1", "phei|q_1|x", "other|q_1|y", "phei|q_1|y|z"} {
		if _, _, ok := parseButtonID(bad); ok {
			t.Errorf("took %q", bad)
		}
	}
	if s := summary(driver.Delivery{Event: driver.EventAsk, Session: session, Text: "Deploy?\n\n  Really   now?"}); s != "claude-code asks: Deploy? Really now?" {
		t.Fatalf("summary %q", s)
	}
	if s := summary(driver.Delivery{Event: driver.EventEnd, Session: session, Title: "Release", Status: "success", Text: "shipped"}); s != "claude-code · Release: Done · shipped" {
		t.Fatalf("run summary %q", s)
	}
}

func TestWebhookIsVerified(t *testing.T) {
	d := newFake(t).driver()
	ctx := context.Background()
	resp, _ := d.HandleInbound(ctx, driver.InboundRequest{Method: http.MethodGet, Path: "/?hub.mode=subscribe&hub.verify_token=" + verifyToken + "&hub.challenge=1158201444"})
	if resp.Status != http.StatusOK || string(resp.Body) != "1158201444" {
		t.Fatalf("verification: %+v", resp)
	}
	if resp, _ := d.HandleInbound(ctx, driver.InboundRequest{Method: http.MethodGet, Path: "/?hub.mode=subscribe&hub.verify_token=nope&hub.challenge=1"}); resp.Status != http.StatusForbidden {
		t.Fatalf("wrong token: %+v", resp)
	}
	req := incoming(textFrom(alice, "wamid.in1", "yes", ""))
	req.Body = append(req.Body[:len(req.Body)-1], ' ', '}')
	if resp, _ := d.HandleInbound(ctx, req); resp.Status != http.StatusUnauthorized {
		t.Fatalf("tampered body: %+v", resp)
	}
	delete(req.Header, "X-Hub-Signature-256")
	if resp, _ := d.HandleInbound(ctx, req); resp.Status != http.StatusUnauthorized {
		t.Fatalf("unsigned: %+v", resp)
	}
}

func TestAnswers(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	r1, _ := d.Deliver(ctx, ask("q_1", driver.KindConfirm))
	if !strings.HasPrefix(r1, alice+"|wamid.1|q_1") || get(f.last(), "to") != alice {
		t.Fatalf("ref %s, sent %v", r1, f.last())
	}
	_, _ = d.Deliver(ctx, ask("q_2", driver.KindChoice, envs...))
	_, _ = d.Deliver(ctx, ask("q_3", driver.KindText))

	answer := func(msgs ...map[string]any) []driver.Answer {
		t.Helper()
		resp, err := d.HandleInbound(ctx, incoming(msgs...))
		if err != nil || resp.Status != http.StatusOK {
			t.Fatalf("%v %+v", err, resp)
		}
		if len(resp.Answers) > 0 && resp.DeferToken == "" {
			t.Fatal("answers without a token")
		}
		return resp.Answers
	}
	got := answer(
		tapFrom(alice, "wamid.in1", "button_reply", "phei|q_1|y"),
		tapFrom(alice, "wamid.in2", "list_reply", "phei|q_2|c|prod"),
		textFrom(alice, "wamid.in3", "phei", "wamid.3"),
		map[string]any{"from": alice, "id": "wamid.in4", "type": "reaction", "reaction": map[string]any{"message_id": "wamid.1", "emoji": "👎"}},
		map[string]any{"from": alice, "id": "wamid.in5", "type": "reaction", "reaction": map[string]any{"message_id": "wamid.2", "emoji": "👍"}}, // not yes/no
	)
	if len(got) != 4 || got[0].QuestionID != "q_1" || string(got[0].Value) != "true" || got[0].Identity != alice ||
		string(got[1].Value) != `"prod"` || got[2].QuestionID != "q_3" || got[2].Text != "phei" || got[3].Text != "👎" {
		t.Fatalf("answers %+v", got)
	}
	// Meta retries: the same message counts once.
	if got := answer(tapFrom(alice, "wamid.in1", "button_reply", "phei|q_1|y")); len(got) != 0 {
		t.Fatalf("a retry counted: %+v", got)
	}
	// Three questions open: an unaddressed text gets a hint, not an answer.
	if got := answer(textFrom(alice, "wamid.in6", "2", "")); len(got) != 0 {
		t.Fatalf("ambiguous: %+v", got)
	}
	if get(f.last(), "context", "message_id") != "wamid.in6" || !strings.Contains(get(f.last(), "text", "body").(string), "Several questions are open") {
		t.Fatalf("hint: %v", f.last())
	}
	// Once only one is open, it does not need a reply.
	_ = d.Close(ctx, alice+"|wamid.1|q_1", driver.Close{Outcome: driver.OutcomeAnswered, AnsweredVia: "whatsapp"})
	_ = d.Close(ctx, alice+"|wamid.3|q_3", driver.Close{Outcome: driver.OutcomeAnswered, AnsweredVia: "whatsapp"})
	if got := answer(textFrom(alice, "wamid.in7", "2", "")); len(got) != 1 || got[0].QuestionID != "q_2" {
		t.Fatalf("the only open one: %+v", got)
	}
	// Strangers hear nothing.
	n := len(f.messages())
	if got := answer(textFrom("4915199999999", "wamid.in8", "hello?", "")); len(got) != 0 || len(f.messages()) != n {
		t.Fatalf("stranger: %+v, %d messages", got, len(f.messages())-n)
	}
}

func TestHowAnswersWent(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	_, _ = d.Deliver(ctx, ask("q_1", driver.KindConfirm))
	resp, _ := d.HandleInbound(ctx, incoming(
		textFrom(alice, "wamid.in1", "maybe", "wamid.1"),
		tapFrom(alice, "wamid.in2", "button_reply", "phei|q_1|y"),
		tapFrom("4915199999999", "wamid.in3", "button_reply", "phei|q_1|n"),
	))
	if _, err := d.CompleteInbound(ctx, resp.DeferToken, []driver.AnswerResult{
		{QuestionID: "q_1", Error: "invalid answer: answer yes or no"},
		{QuestionID: "q_1", Accepted: true},
		{QuestionID: "q_1", Error: `forbidden: whatsapp identity "4915199999999" is no known user`},
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "feedback", func() bool { return len(f.messages()) == 3 })
	time.Sleep(50 * time.Millisecond)
	msgs := f.messages()
	if len(msgs) != 3 {
		t.Fatalf("%d messages", len(msgs))
	}
	expl, react := msgs[1], msgs[2]
	if get(expl, "context", "message_id") != "wamid.in1" || get(expl, "text", "body") != "phei did not take that: answer yes or no\nReply yes or no." {
		t.Fatalf("explanation %v", expl)
	}
	if get(react, "type") != "reaction" || get(react, "reaction", "message_id") != "wamid.in2" || get(react, "reaction", "emoji") != "✅" {
		t.Fatalf("reaction %v", react)
	}
}

func TestTheWindow(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	var later atomic.Int64 // how far the clock is ahead
	d.Now = func() time.Time { return time.Now().Add(time.Duration(later.Load())) }
	ctx := context.Background()

	// WhatsApp refuses at once: the template goes out, the question waits.
	f.mu.Lock()
	f.refuse[alice] = true
	f.mu.Unlock()
	r, err := d.Deliver(ctx, ask("q_1", driver.KindConfirm))
	if err != nil {
		t.Fatal(err)
	}
	tpl := f.last()
	if get(tpl, "type") != "template" || get(tpl, "template", "name") != "phei_notification" || get(tpl, "template", "language", "code") != "en" ||
		r != alice+"|"+tpl["id"].(string)+"|q_1" {
		t.Fatalf("template %v as %s", tpl, r)
	}
	param := get(tpl, "template", "components").([]any)[0].(map[string]any)["parameters"].([]any)[0].(map[string]any)["text"]
	if param != "claude-code asks: Which environment? · answer in phei: https://phei.example.com/q/q_1" {
		t.Fatalf("parameter %v", param)
	}
	// Now the window is known closed: no free-form try, straight to the template.
	_, _ = d.Deliver(ctx, ask("q_2", driver.KindConfirm))
	_, _ = d.Deliver(ctx, driver.Delivery{Event: driver.EventEnd, RunID: "r_1", Session: session, Recipient: alice, Title: "Release", Status: "success"})
	if n := len(f.messages()); n != 3 {
		t.Fatalf("%d messages, want 3 templates", n)
	}
	// q_2 is settled meanwhile; when alice taps the template's button,
	// only q_1 follows.
	_ = d.Close(ctx, alice+"|x|q_2", driver.Close{Outcome: driver.OutcomeAnswered, AnsweredVia: "inbox"})
	f.mu.Lock()
	f.refuse[alice] = false
	f.mu.Unlock()
	resp, _ := d.HandleInbound(ctx, incoming(map[string]any{"from": alice, "id": "wamid.in1", "type": "button", "button": map[string]any{"payload": "Show", "text": "Show"}}))
	if len(resp.Answers) != 0 {
		t.Fatalf("a template button answered: %+v", resp.Answers)
	}
	eventually(t, "the waiting question", func() bool { return len(f.messages()) == 4 })
	time.Sleep(50 * time.Millisecond)
	if m := f.messages(); len(m) != 4 || get(m[3], "interactive", "footer", "text") != "phei q_1" {
		t.Fatalf("after the window opened: %v", m[len(m)-1])
	}

	// WhatsApp refuses later, in a status: the same.
	_, _ = d.Deliver(ctx, ask("q_3", driver.KindText))
	sentID := f.last()["id"].(string)
	resp, _ = d.HandleInbound(ctx, statusOf(sentID, "failed", errReengage))
	if resp.Status != http.StatusOK {
		t.Fatalf("status: %+v", resp)
	}
	eventually(t, "the template", func() bool { return get(f.last(), "type") == "template" })
	_, _ = d.HandleInbound(ctx, incoming(textFrom(alice, "wamid.in2", "hi", "")))
	eventually(t, "q_3 again", func() bool { b, _ := get(f.last(), "text", "body").(string); return strings.HasSuffix(b, "phei q_3") })

	// A day after alice last wrote, phei knows without asking.
	later.Store(int64(25 * time.Hour))
	_, _ = d.Deliver(ctx, ask("q_4", driver.KindConfirm))
	if get(f.last(), "type") != "template" {
		t.Fatalf("after a day: %v", f.last())
	}
}

func TestClosing(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	r, _ := d.Deliver(ctx, ask("q_1", driver.KindChoice, envs...))
	_ = d.Close(ctx, r, driver.Close{Outcome: driver.OutcomeAnswered, AnsweredBy: "bob", AnsweredVia: "teams", Value: json.RawMessage(`"prod"`)})
	if m := f.last(); get(m, "context", "message_id") != "wamid.1" || get(m, "text", "body") != "✅ Answered by bob via teams: Production" {
		t.Fatalf("settled: %v", m)
	}
	r, _ = d.Deliver(ctx, ask("q_2", driver.KindConfirm))
	n := len(f.messages())
	_ = d.Close(ctx, r, driver.Close{Outcome: driver.OutcomeAnswered, AnsweredBy: "alice", AnsweredVia: "whatsapp", Value: json.RawMessage(`true`)})
	if len(f.messages()) != n {
		t.Fatal("an answer given here was announced again")
	}
}
