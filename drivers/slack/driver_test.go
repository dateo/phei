package slack

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

var session = driver.Session{ID: "s1", Agent: "claude-code", Principal: "alice"}

func ask(id, kind string) driver.Delivery {
	return driver.Delivery{
		Event: driver.EventAsk, QuestionID: id, Session: session, Recipient: alice, Channel: "slack",
		Text: "Deploy 1.4.2 to prod? <!channel>", Kind: kind, AnswerURL: "https://phei.example.com/q/" + id,
	}
}

func split(ref string) (channel, ts string) {
	p := strings.Split(ref, "|")
	return p[0], p[1]
}

func TestDeliverQuestion(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ref, err := d.Deliver(context.Background(), ask("q_1", driver.KindConfirm))
	if err != nil {
		t.Fatal(err)
	}
	post := f.requests("chat.postMessage")[0]
	if post.Body["channel"] != alice || post.Auth != "Bearer "+botToken || !strings.HasPrefix(post.Body["text"].(string), "claude-code asks: Deploy") {
		t.Fatalf("post: %v", post.Body)
	}
	b, _ := json.Marshal(post.Body["blocks"])
	contains(t, string(b), `"block_id":"phei:q_1"`, `"action_id":"phei_yes"`, `"action_id":"phei_no"`, `"url":"https://phei.example.com/q/q_1"`,
		"`phei q_1`", "\\u0026lt;!channel\\u0026gt;")
	if strings.Contains(string(b), "<!channel>") {
		t.Fatal("an agent's text can notify the channel")
	}
	if ch, ts := split(ref); ch != "D_ALICE" || ts == "" {
		t.Fatalf("ref %s", ref)
	}

	many := ask("q_2", driver.KindChoice)
	for _, l := range strings.Fields("a b c d e f") {
		many.Options = append(many.Options, driver.Option{ID: l, Label: strings.ToUpper(l)})
	}
	_, blocks := questionBlocks(many)
	raw, _ := json.Marshal(blocks)
	contains(t, string(raw), `"type":"static_select"`, `"value":"f"`)
}

func TestButtons(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	ch := f.listen(d)
	channel, ts := split(must(d.Deliver(ctx, ask("q_1", driver.KindConfirm))))

	id := f.push("interactive", click("q_1", channel, ts, actNo, "false"))
	if string(f.ack(t, id)) != "null" {
		t.Fatal("a click is acked without a payload")
	}
	a := receive(t, ch)
	if a.QuestionID != "q_1" || a.Identity != alice || string(a.Value) != "false" || a.Token == "" {
		t.Fatalf("answer %+v", a)
	}
	// Accepted: the message is updated by Close, nothing else.
	_, _ = d.CompleteInbound(ctx, a.Token, []driver.AnswerResult{{QuestionID: "q_1", Accepted: true, Status: "answered"}})
	if n := len(f.requests("chat.postEphemeral")); n != 0 {
		t.Fatalf("%d ephemeral messages", n)
	}
	// Too late: only the clicker learns who was faster.
	f.push("interactive", click("q_1", channel, ts, actYes, "true"))
	a = receive(t, ch)
	_, _ = d.CompleteInbound(ctx, a.Token, []driver.AnswerResult{{QuestionID: "q_1", Status: "answered", AnsweredBy: "bob", AnsweredVia: "teams", Value: json.RawMessage("false")}})
	eph := f.requests("chat.postEphemeral")
	if len(eph) != 1 || eph[0].Body["user"] != alice || eph[0].Body["text"] != "This was already answered by bob via teams: No" {
		t.Fatalf("ephemeral: %+v", eph)
	}

	// The link button is no answer.
	f.push("interactive", click("q_1", channel, ts, actLink, ""))
	none(t, ch)

	// Close replaces the buttons with the outcome.
	if err := d.Close(ctx, channel+"|"+ts+"|q_1", driver.Close{Outcome: driver.OutcomeAnswered, AnsweredBy: "alice", AnsweredVia: "slack", Value: json.RawMessage("false")}); err != nil {
		t.Fatal(err)
	}
	got := f.blocksOf(channel, ts)
	contains(t, got, "✅ Answered by alice via slack: *No*", "`phei q_1`")
	if strings.Contains(got, "phei_yes") {
		t.Fatal("buttons left on a settled question")
	}
}

func TestSelect(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ch := f.listen(d)
	f.push("interactive", click("q_9", "D_ALICE", "1.1", actSelect, "prod"))
	if a := receive(t, ch); string(a.Value) != `"prod"` {
		t.Fatalf("answer %+v", a)
	}
}

func TestTextForm(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	ch := f.listen(d)
	channel, ts := split(must(d.Deliver(ctx, ask("q_1", driver.KindText))))

	f.push("interactive", click("q_1", channel, ts, actOpen, "q_1"))
	eventually(t, "views.open", func() bool { return len(f.requests("views.open")) == 1 })
	open := f.requests("views.open")[0]
	view := open.Body["view"].(map[string]any)
	if open.Body["trigger_id"] != "trig-1" || view["callback_id"] != modalID {
		t.Fatalf("views.open: %v", open.Body)
	}
	var m meta
	_ = json.Unmarshal([]byte(view["private_metadata"].(string)), &m)
	if m.Question != "q_1" || m.Kind != "text" || m.Channel != channel || m.TS != ts {
		t.Fatalf("meta %+v", m)
	}

	id := f.push("interactive", submit(m, map[string]map[string]any{inAnswer: {inValue: map[string]any{"type": "plain_text_input", "value": " blue-green "}}}))
	a := receive(t, ch)
	if string(a.Value) != `"blue-green"` {
		t.Fatalf("answer %+v", a)
	}
	// The form waits for phei's verdict: refused, the reason shows in it.
	_, _ = d.CompleteInbound(ctx, a.Token, []driver.AnswerResult{{QuestionID: "q_1", Status: "pending", Error: "forbidden: slack identity \"U_ALICE\" is no known user"}})
	var payload struct {
		Action string            `json:"response_action"`
		Errors map[string]string `json:"errors"`
	}
	_ = json.Unmarshal(f.ack(t, id), &payload)
	if payload.Action != "errors" || !strings.Contains(payload.Errors[inAnswer], "no known user") {
		t.Fatalf("ack payload %+v", payload)
	}

	// Accepted: the form just closes.
	id = f.push("interactive", submit(m, map[string]map[string]any{inAnswer: {inValue: map[string]any{"value": "x"}}}))
	a = receive(t, ch)
	_, _ = d.CompleteInbound(ctx, a.Token, []driver.AnswerResult{{QuestionID: "q_1", Accepted: true}})
	if string(f.ack(t, id)) != "null" {
		t.Fatal("accepted form not closed")
	}
}

func TestFormFields(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ch := f.listen(d)
	q := ask("q_1", driver.KindForm)
	q.Schema = json.RawMessage(`{"properties":{"version":{"type":"string","title":"Version"},"replicas":{"type":"integer"},"canary":{"type":"boolean"},"env":{"enum":["stg","prod"]}},"required":["version"]}`)
	v := modal(&q, meta{Question: "q_1", Kind: "form"})
	raw, _ := json.Marshal(v)
	contains(t, string(raw), `"block_id":"f_version"`, `"type":"number_input"`, `"is_decimal_allowed":false`, `"type":"checkboxes"`, `"type":"static_select"`)
	var m meta
	_ = json.Unmarshal([]byte(v["private_metadata"].(string)), &m)

	values := map[string]map[string]any{
		"f_version":  {inValue: map[string]any{"value": "1.4.2"}},
		"f_replicas": {inValue: map[string]any{"value": "3"}},
		"f_canary":   {inValue: map[string]any{"selected_options": []any{map[string]any{"value": "true"}}}},
		"f_env":      {inValue: map[string]any{"selected_option": map[string]any{"value": "prod"}}},
	}
	f.push("interactive", submit(m, values))
	if a := receive(t, ch); string(a.Value) != `{"canary":true,"env":"prod","replicas":3,"version":"1.4.2"}` {
		t.Fatalf("answer %s", a.Value)
	}
	values["f_replicas"] = map[string]any{inValue: map[string]any{"value": "three"}}
	values["f_canary"] = map[string]any{inValue: map[string]any{"selected_options": []any{}}}
	id := f.push("interactive", submit(m, values))
	if !strings.Contains(string(f.ack(t, id)), `"f_replicas":"replicas: not a whole number"`) {
		t.Fatalf("bad number ack: %s", f.ack(t, id))
	}
	none(t, ch)
}

func TestSlowPhei(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	d.ModalWait = 50 * time.Millisecond
	ch := f.listen(d)
	m := meta{Question: "q_1", Kind: "text", Channel: "D_ALICE", TS: "1.1"}
	id := f.push("interactive", submit(m, map[string]map[string]any{inAnswer: {inValue: map[string]any{"value": "x"}}}))
	a := receive(t, ch)
	if string(f.ack(t, id)) != "null" {
		t.Fatal("the form was not closed in time")
	}
	_, _ = d.CompleteInbound(context.Background(), a.Token, []driver.AnswerResult{{QuestionID: "q_1", Status: "expired"}})
	if eph := f.requests("chat.postEphemeral"); len(eph) != 1 || eph[0].Body["text"] != "This question is closed." {
		t.Fatalf("late verdict: %+v", eph)
	}
}

func TestReplies(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	ch := f.listen(d)
	channel, ts := split(must(d.Deliver(ctx, ask("q_1", driver.KindConfirm))))

	f.push("events_api", message(channel, "2.1", ts, alice, "ja"))
	a := receive(t, ch)
	if a.QuestionID != "q_1" || a.Text != "ja" || len(a.Value) != 0 {
		t.Fatalf("answer %+v", a)
	}
	_, _ = d.CompleteInbound(ctx, a.Token, []driver.AnswerResult{{QuestionID: "q_1", Accepted: true}})
	if r := f.requests("reactions.add"); len(r) != 1 || r[0].Body["timestamp"] != "2.1" || r[0].Body["name"] != "white_check_mark" {
		t.Fatalf("reaction %+v", r)
	}
	// Unreadable: the reason, in the thread.
	f.push("events_api", message(channel, "2.2", ts, alice, "maybe"))
	a = receive(t, ch)
	_, _ = d.CompleteInbound(ctx, a.Token, []driver.AnswerResult{{QuestionID: "q_1", Status: "pending", Error: "invalid answer: answer yes or no"}})
	posts := f.requests("chat.postMessage")
	last := posts[len(posts)-1].Body
	if last["thread_ts"] != ts || last["text"] != "phei did not take that: answer yes or no" {
		t.Fatalf("explanation %v", last)
	}
	// A reply straight in the DM answers the only open question.
	f.push("events_api", message(channel, "2.3", "", alice, "yes"))
	if a := receive(t, ch); a.QuestionID != "q_1" {
		t.Fatalf("answer %+v", a)
	}
	// Bots, edits and repeats are no answers.
	bot := message(channel, "2.4", ts, alice, "yes")
	bot["event"].(map[string]any)["bot_id"] = "B_PHEI"
	f.push("events_api", bot)
	edit := message(channel, "2.5", ts, alice, "no")
	edit["event"].(map[string]any)["subtype"] = "message_changed"
	f.push("events_api", edit)
	f.push("events_api", message(channel, "2.1", ts, alice, "ja"))
	none(t, ch)

	// Two open: ask for the thread.
	_, _ = d.Deliver(ctx, ask("q_2", driver.KindText))
	f.push("events_api", message(channel, "2.6", "", alice, "yes"))
	none(t, ch)
	posts = f.requests("chat.postMessage")
	contains(t, posts[len(posts)-1].Body["text"].(string), "reply in the thread")
}

func TestReplyAfterRestart(t *testing.T) {
	f := newFake(t)
	channel, ts := split(must(f.driver().Deliver(context.Background(), ask("q_1", driver.KindConfirm))))
	d := f.driver()
	ch := f.listen(d)
	f.push("events_api", message(channel, "3.1", ts, alice, "no"))
	if a := receive(t, ch); a.QuestionID != "q_1" || a.Text != "no" {
		t.Fatalf("answer %+v", a)
	}
	// The form of a forgotten question takes the answer as typed.
	v := modal(nil, meta{Question: "q_1"})
	raw, _ := json.Marshal(v)
	contains(t, string(raw), "no longer has this question")
}

func TestReconnect(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ch := f.listen(d)
	f.disconnect()
	eventually(t, "reconnect", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.opens >= 2 && len(f.conns) == 1 })
	f.push("interactive", click("q_1", "D_ALICE", "1.1", actYes, "true"))
	if a := receive(t, ch); string(a.Value) != "true" {
		t.Fatalf("answer %+v", a)
	}
}

func TestBadTokens(t *testing.T) {
	f := newFake(t)
	d := &Driver{HTTP: f.srv.Client()}
	_ = d.Configure(context.Background(), f.config("xoxb-wrong"))
	if _, err := d.Deliver(context.Background(), ask("q_1", driver.KindText)); err == nil || !strings.Contains(err.Error(), "invalid_auth") {
		t.Fatalf("deliver: %v", err)
	}
	if err := (&Driver{}).Configure(context.Background(), json.RawMessage(`{"bot_token":"x"}`)); err == nil {
		t.Fatal("configured without an app token")
	}
}

func must(s string, err error) string {
	if err != nil {
		panic(err)
	}
	return s
}
