package signal

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

const alice = "+4915111111111"

var session = driver.Session{ID: "s1", Agent: "claude-code", Principal: "alice"}

func ask(id, kind string) driver.Delivery {
	return driver.Delivery{
		Event: driver.EventAsk, QuestionID: id, Session: session, Recipient: alice, Channel: "signal",
		Text: "Which environment?", Kind: kind, AnswerURL: "https://phei.example.com/q/" + id,
		Options: []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}},
	}
}

func contains(t *testing.T, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Errorf("%q lacks %q", s, w)
		}
	}
}

func TestConfigure(t *testing.T) {
	d := &Driver{}
	if err := d.Configure(context.Background(), json.RawMessage(`{}`)); err != nil || d.cfg.URL != "http://127.0.0.1:8080" {
		t.Fatalf("default: %v %q", err, d.cfg.URL)
	}
	for _, bad := range []string{`{"url": "tcp://localhost:7583"}`, `{"url": "localhost:8080"}`} {
		if err := (&Driver{}).Configure(context.Background(), json.RawMessage(bad)); err == nil {
			t.Errorf("took %s", bad)
		}
	}
}

func TestRender(t *testing.T) {
	q := ask("q_1", driver.KindChoice)
	q.Default = json.RawMessage(`"stg"`)
	contains(t, render(q), "❓ claude-code asks:\nWhich environment?", "1. Staging\n2. Production\nReply with a number.",
		"If nobody answers in time: Staging", "Answer in phei: https://phei.example.com/q/q_1")
	if !strings.HasSuffix(render(q), "\nphei q_1") {
		t.Fatalf("no marker at the end: %q", render(q))
	}
	contains(t, render(ask("q_2", driver.KindConfirm)), "Reply yes or no, or react 👍 or 👎.")
	form := ask("q_3", driver.KindForm)
	form.Schema = json.RawMessage(`{"properties":{"version":{"type":"string","title":"Version"},"replicas":{"type":"integer"}},"required":["version"]}`)
	contains(t, render(form), "• version (Version; required)", "• replicas (integer)", `one "field: value" line per field`)
	run := driver.Delivery{Event: driver.EventProgress, Session: session, Title: "Release", Percent: 40, Text: "node 2 of 5"}
	contains(t, render(run), "claude-code · Release\n⏳ Running ▓▓▓▓░░░░░░ 40%\nnode 2 of 5")
	contains(t, renderSettled(&q, "q_1", driver.Close{Outcome: driver.OutcomeAnswered, AnsweredBy: "bob", AnsweredVia: "teams", Value: json.RawMessage(`"prod"`)}),
		"claude-code asked:", "✅ Answered by bob via teams: Production", "phei q_1")
}

func TestEditsStayWithinSignalsLimits(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	run := driver.Delivery{Event: driver.EventStart, RunID: "r_1", Session: session, Recipient: alice, Title: "Release"}
	r, err := d.Deliver(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	start := f.requests("send")[0]
	if start.Params["recipient"].([]any)[0] != alice || start.Params["account"] != phei || start.Params["editTimestamp"] != nil {
		t.Fatalf("start: %v", start.Params)
	}
	_, ts, _, _ := parseRef(r)

	// Progress every 30 seconds for three hours: edits after 0, 1, 2, 4,
	// 8, 16 and 32 minutes, and none after.
	run.Event = driver.EventProgress
	sent := time.UnixMilli(ts)
	var at []time.Duration
	for i := range 360 {
		now := sent.Add(time.Duration(i) * 30 * time.Second)
		d.Now = func() time.Time { return now }
		before := len(f.requests("send"))
		run.Percent = float64(i) / 4
		if err := d.Update(ctx, r, run); err != nil {
			t.Fatal(err)
		}
		if len(f.requests("send")) > before {
			at = append(at, now.Sub(sent))
		}
	}
	want := []time.Duration{0, time.Minute, 3 * time.Minute, 7 * time.Minute, 15 * time.Minute, 31 * time.Minute, 63 * time.Minute}
	if fmt.Sprint(at) != fmt.Sprint(want) {
		t.Fatalf("progress edits at %v, want %v", at, want)
	}
	edits := f.requests("send")[1:]
	for _, e := range edits {
		if int64(e.Params["editTimestamp"].(float64)) != ts {
			t.Fatalf("edit of another message: %v", e.Params)
		}
	}
	run.Event, run.Status, run.Text = driver.EventEnd, "success", "shipped"
	for range 4 { // the end may still edit, up to the limit
		_ = d.Update(ctx, r, run)
	}
	sends := f.requests("send")
	last := sends[len(sends)-1]
	if len(sends) != 1+maxEdits+1 || last.Params["editTimestamp"] != nil || int64(last.Params["quoteTimestamp"].(float64)) != ts || last.Params["quoteAuthor"] != phei {
		t.Fatalf("past the limit the end must be a new message quoting the start: %d sends, last %v", len(sends), last.Params)
	}
	contains(t, f.text(ts), "✅ Done", "shipped")
}

func TestOldOrUneditableMessagesGetANewOne(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	r, _ := d.Deliver(ctx, ask("q_1", driver.KindConfirm))
	_, ts, _, _ := parseRef(r)

	// A day later, progress would be dropped and a close is a new message.
	d.Now = func() time.Time { return time.UnixMilli(ts).Add(editWindow + time.Minute) }
	if err := d.Close(ctx, r, driver.Close{Outcome: driver.OutcomeExpired}); err != nil {
		t.Fatal(err)
	}
	sends := f.requests("send")
	if len(sends) != 2 || sends[1].Params["editTimestamp"] != nil || !strings.Contains(sends[1].Params["message"].(string), "⌛ Nobody answered in time") {
		t.Fatalf("sends: %v", sends)
	}

	// When signal-cli refuses the edit, the same.
	d.Now = nil
	r2, _ := d.Deliver(ctx, ask("q_2", driver.KindConfirm))
	f.mu.Lock()
	f.failEdits = true
	f.mu.Unlock()
	if err := d.Close(ctx, r2, driver.Close{Outcome: driver.OutcomeCancelled}); err != nil {
		t.Fatal(err)
	}
	sends = f.requests("send")
	if last := sends[len(sends)-1]; last.Params["editTimestamp"] != nil || !strings.Contains(last.Params["message"].(string), "withdrew") {
		t.Fatalf("last send: %v", last.Params)
	}
}

func answersOf(t *testing.T, d *Driver) <-chan driver.Answer {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := d.Answers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func next(t *testing.T, ch <-chan driver.Answer) driver.Answer {
	t.Helper()
	select {
	case a := <-ch:
		return a
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
	return driver.Answer{}
}

func TestRepliesFindTheirQuestion(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	ch := answersOf(t, d)
	eventually(t, "subscription", func() bool { return f.subscribers() == 1 })

	r1, _ := d.Deliver(ctx, ask("q_1", driver.KindChoice))
	_, ts1, _, _ := parseRef(r1)

	// The only open question: a plain message answers it.
	f.push(from(alice, "uuid-a", "2", 1, nil))
	if a := next(t, ch); a.QuestionID != "q_1" || a.Identity != alice || a.Text != "2" || a.Token == "" {
		t.Fatalf("answer %+v", a)
	}
	f.push(from(alice, "uuid-a", "2", 1, nil)) // the same message again
	r2, _ := d.Deliver(ctx, ask("q_2", driver.KindConfirm))
	_, ts2, _, _ := parseRef(r2)

	// Two open: a plain message gets told to quote, a quote answers.
	f.push(from(alice, "uuid-a", "yes", 2, nil))
	eventually(t, "the hint", func() bool {
		for _, c := range f.requests("send") {
			if strings.Contains(c.Params["message"].(string), "Several questions are open") && c.Params["quoteTimestamp"] == float64(2) {
				return true
			}
		}
		return false
	})
	f.push(from(alice, "uuid-a", "yes", 3, &quote{ID: ts2, AuthorNumber: phei}))
	if a := next(t, ch); a.QuestionID != "q_2" || a.Text != "yes" {
		t.Fatalf("quoted answer %+v", a)
	}
	// A reaction answers too.
	f.push(envelope{SourceNumber: alice, SourceUUID: "uuid-a", Timestamp: 4, DataMessage: &dataMessage{Timestamp: 4,
		Reaction: &reaction{Emoji: "👍", TargetAuthorNumber: phei, TargetSentTimestamp: ts2}}})
	if a := next(t, ch); a.QuestionID != "q_2" || a.Text != "👍" || a.Identity != alice {
		t.Fatalf("reaction %+v", a)
	}
	// After a restart the quoted text names the question.
	f.push(from(alice, "uuid-a", "1", 5, &quote{ID: 42, AuthorNumber: phei, Text: "❓ x asks:\n…\nphei q_9"}))
	if a := next(t, ch); a.QuestionID != "q_9" || a.Identity != alice {
		t.Fatalf("restart %+v", a)
	}
	// A stranger quoting the question is still the stranger.
	f.push(from("+4915199999999", "uuid-m", "1", 6, &quote{ID: ts1, AuthorNumber: phei}))
	if a := next(t, ch); a.QuestionID != "q_1" || a.Identity != "+4915199999999" {
		t.Fatalf("stranger %+v", a)
	}
	// A stranger reacting is ignored, groups too; and strangers without a
	// question get no reply.
	f.push(envelope{SourceNumber: "+4915199999999", DataMessage: &dataMessage{Timestamp: 7, Reaction: &reaction{Emoji: "👍", TargetSentTimestamp: ts2}}})
	g := "yes"
	f.push(envelope{SourceNumber: alice, DataMessage: &dataMessage{Timestamp: 8, Message: &g, GroupInfo: map[string]any{"groupId": "x"}}})
	f.push(from("+4915188888888", "", "hello?", 9, nil))
	// The uuid form of the address works too.
	r3, _ := d.Deliver(ctx, driver.Delivery{Event: driver.EventAsk, QuestionID: "q_3", Session: session, Recipient: "UUID-B", Kind: driver.KindText, Text: "Name?"})
	_ = r3
	f.push(from("", "uuid-b", "phei", 10, nil))
	if a := next(t, ch); a.QuestionID != "q_3" || a.Identity != "UUID-B" {
		t.Fatalf("uuid %+v", a)
	}
	select {
	case a := <-ch:
		t.Fatalf("unexpected answer %+v", a)
	case <-time.After(100 * time.Millisecond):
	}
	for _, c := range f.requests("send") {
		if c.Params["recipient"].([]any)[0] == "+4915188888888" {
			t.Fatal("a stranger got a reply")
		}
	}
}

func TestStreamResumesAfterADrop(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ch := answersOf(t, d)
	eventually(t, "subscription", func() bool { return f.subscribers() == 1 })
	_, _ = d.Deliver(context.Background(), ask("q_1", driver.KindText))
	f.push(from(alice, "", "first", 1, nil))
	next(t, ch)
	f.drop()
	eventually(t, "resubscription", func() bool { return f.subscribers() == 1 })
	f.push(from(alice, "", "second", 2, nil))
	if a := next(t, ch); a.Text != "second" {
		t.Fatalf("%+v", a)
	}
	f.mu.Lock()
	ids := append([]string(nil), f.lastIDs...)
	f.mu.Unlock()
	if len(ids) != 2 || ids[0] != "" || ids[1] != "1" {
		t.Fatalf("Last-Event-IDs %q", ids)
	}
}

func TestHowRepliesWent(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	ch := answersOf(t, d)
	eventually(t, "subscription", func() bool { return f.subscribers() == 1 })
	_, _ = d.Deliver(ctx, ask("q_1", driver.KindConfirm))

	f.push(from(alice, "", "maybe", 11, nil))
	a := next(t, ch)
	_, _ = d.CompleteInbound(ctx, a.Token, []driver.AnswerResult{{QuestionID: "q_1", Error: "invalid answer: answer yes or no"}})
	f.push(from(alice, "", "yes", 12, nil))
	a = next(t, ch)
	_, _ = d.CompleteInbound(ctx, a.Token, []driver.AnswerResult{{QuestionID: "q_1", Accepted: true}})

	sends := f.requests("send")
	last := sends[len(sends)-1].Params
	if !strings.Contains(last["message"].(string), "phei did not take that: answer yes or no\nReply yes or no") || last["quoteTimestamp"] != float64(11) || last["quoteAuthor"] != alice {
		t.Fatalf("explanation %v", last)
	}
	re := f.requests("sendReaction")
	if len(re) != 1 || re[0].Params["emoji"] != "✅" || re[0].Params["targetTimestamp"] != float64(12) || re[0].Params["targetAuthor"] != alice {
		t.Fatalf("reaction %v", re)
	}
}
