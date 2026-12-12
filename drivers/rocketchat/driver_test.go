package rocketchat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dateo/phei/pkg/driver"
)

var session = driver.Session{ID: "s1", Agent: "claude-code", Principal: "alice"}

func ask(id, kind string) driver.Delivery {
	return driver.Delivery{
		Event: driver.EventAsk, QuestionID: id, Session: session, Recipient: "alice", Channel: "rocketchat",
		Text: "Deploy 1.4.2 to prod?\n@all please look", Kind: kind, AnswerURL: "https://phei.example.com/q/" + id,
	}
}

func TestDeliverQuestion(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ref, err := d.Deliver(context.Background(), ask("q_1", driver.KindConfirm))
	if err != nil {
		t.Fatal(err)
	}
	dm := f.requests("/api/v1/dm.create")
	if len(dm) != 1 || dm[0].Body["username"] != "alice" || dm[0].Auth != botID+"/"+botToken {
		t.Fatalf("dm: %+v", dm)
	}
	sent := f.requests("/api/v1/chat.sendMessage")
	msg := sent[0].Body["message"].(map[string]any)
	if msg["rid"] != "dm-alice" || ref != "dm-alice|m1|q_1" {
		t.Fatalf("sent %v as %s", msg, ref)
	}
	contains(t, msg["msg"].(string), "*claude-code asks:*", "> Deploy 1.4.2 to prod?", "Reply *yes* or *no* in this thread",
		"[Answer in phei](https://phei.example.com/q/q_1)", "`phei q_1`", "@​all")
	if strings.Contains(msg["msg"].(string), "@all") {
		t.Fatal("an agent's text can mention @all")
	}

	// The DM is reused.
	_, _ = d.Deliver(context.Background(), ask("q_2", driver.KindText))
	if n := len(f.requests("/api/v1/dm.create")); n != 1 {
		t.Fatalf("%d dm.create calls", n)
	}
}

func TestRenderKinds(t *testing.T) {
	choice := ask("q_1", driver.KindChoice)
	choice.Options = []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}}
	choice.Default = json.RawMessage(`"stg"`)
	contains(t, render(choice), "1. Staging\n2. Production", "Reply with a number", "_If nobody answers in time: Staging_")

	form := ask("q_2", driver.KindForm)
	form.Schema = json.RawMessage(`{"properties":{"version":{"type":"string","title":"Version"},"replicas":{"type":"integer"},"env":{"enum":["stg","prod"]}},"required":["version"]}`)
	contains(t, render(form), "• `version` Version *required*", "• `replicas` (integer)", "• `env` (one of stg, prod)", "one `field: value` line per field")

	run := driver.Delivery{Event: driver.EventProgress, Session: session, Title: "Release", Percent: 40, Text: "node 2 of 5"}
	contains(t, render(run), "*claude-code* · *Release*", "⏳ Running ▓▓▓▓░░░░░░ 40%", "node 2 of 5")
	run.Status = "failure"
	contains(t, render(run), "❌ Failed")
}

func TestThreadReplies(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	ch := f.listen(d)
	ref, _ := d.Deliver(ctx, ask("q_1", driver.KindConfirm))
	qmsg := strings.Split(ref, "|")[1]

	f.push(rcMessage{ID: "u1", RID: "dm-alice", TMID: qmsg, Msg: "yes", U: rcUser{ID: "alice-id", Username: "alice"}})
	a := receive(t, ch)
	if a.QuestionID != "q_1" || a.Identity != "alice" || a.Text != "yes" || a.Token == "" || len(a.Value) != 0 {
		t.Fatalf("answer %+v", a)
	}

	// phei took it: a ✅ on the reply.
	_, _ = d.CompleteInbound(ctx, a.Token, []driver.AnswerResult{{QuestionID: "q_1", Accepted: true, Status: "answered"}})
	if r := f.requests("/api/v1/chat.react"); len(r) != 1 || r[0].Body["messageId"] != "u1" {
		t.Fatalf("react: %+v", r)
	}
	// phei could not read it: the reason, in the thread.
	f.push(rcMessage{ID: "u2", RID: "dm-alice", TMID: qmsg, Msg: "maybe", U: rcUser{ID: "alice-id", Username: "alice"}})
	a = receive(t, ch)
	_, _ = d.CompleteInbound(ctx, a.Token, []driver.AnswerResult{{QuestionID: "q_1", Status: "pending", Error: "invalid answer: answer yes or no"}})
	sent := f.requests("/api/v1/chat.sendMessage")
	last := sent[len(sent)-1].Body["message"].(map[string]any)
	if last["tmid"] != qmsg || last["msg"] != "phei did not take that: answer yes or no" {
		t.Fatalf("explanation: %v", last)
	}

	// The bot's own messages, system messages and edits are not answers.
	f.push(rcMessage{ID: "b1", RID: "dm-alice", TMID: qmsg, Msg: "yes", U: rcUser{ID: botID, Username: "phei"}})
	f.push(rcMessage{ID: "s1", RID: "dm-alice", Msg: "alice joined", T: "uj", U: rcUser{ID: "alice-id", Username: "alice"}})
	f.push(rcMessage{ID: "e1", RID: "dm-alice", TMID: qmsg, Msg: "no", EditedAt: json.RawMessage(`{"$date":1}`), U: rcUser{ID: "alice-id", Username: "alice"}})
	f.push(rcMessage{ID: "u1", RID: "dm-alice", TMID: qmsg, Msg: "yes", U: rcUser{ID: "alice-id", Username: "alice"}}) // redelivered
	none(t, ch)
}

func TestDirectReplies(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	ch := f.listen(d)
	user := rcUser{ID: "alice-id", Username: "alice"}

	// Nothing open: a hint, no answer.
	_, _ = d.Deliver(ctx, driver.Delivery{Event: driver.EventStart, RunID: "r_1", Session: session, Recipient: "alice", Title: "Release"})
	f.push(rcMessage{ID: "u0", RID: "dm-alice", Msg: "hello?", U: user})
	none(t, ch)
	eventually(t, "hint", func() bool { return len(f.requests("/api/v1/chat.sendMessage")) == 2 })

	// One open: a reply in the DM answers it.
	_, _ = d.Deliver(ctx, ask("q_1", driver.KindText))
	f.push(rcMessage{ID: "u1", RID: "dm-alice", Msg: "blue-green", U: user})
	if a := receive(t, ch); a.QuestionID != "q_1" || a.Text != "blue-green" {
		t.Fatalf("answer %+v", a)
	}

	// Two open: which one is unclear, so ask for the thread.
	_, _ = d.Deliver(ctx, ask("q_2", driver.KindConfirm))
	f.push(rcMessage{ID: "u2", RID: "dm-alice", Msg: "yes", U: user})
	none(t, ch)
	sent := f.requests("/api/v1/chat.sendMessage")
	contains(t, sent[len(sent)-1].Body["message"].(map[string]any)["msg"].(string), "reply in the thread")

	// Once one is settled, the other is the only one again.
	ref1 := "dm-alice|" + d.byID["q_1"].msgID + "|q_1"
	if err := d.Close(ctx, ref1, driver.Close{Outcome: driver.OutcomeAnswered, AnsweredBy: "alice", AnsweredVia: "rocketchat", Value: json.RawMessage(`"blue-green"`)}); err != nil {
		t.Fatal(err)
	}
	contains(t, f.text(d.byID["q_1"].msgID), "*claude-code asked:*", "✅ Answered by alice via rocketchat: *blue-green*", "`phei q_1`")
	f.push(rcMessage{ID: "u3", RID: "dm-alice", Msg: "yes", U: user})
	if a := receive(t, ch); a.QuestionID != "q_2" {
		t.Fatalf("answer %+v", a)
	}
}

func TestThreadReplyAfterRestart(t *testing.T) {
	f := newFake(t)
	ref, _ := f.driver().Deliver(context.Background(), ask("q_1", driver.KindConfirm))
	qmsg := strings.Split(ref, "|")[1]

	d := f.driver() // a new plugin process knows nothing
	ch := f.listen(d)
	f.push(rcMessage{ID: "u1", RID: "dm-alice", TMID: qmsg, Msg: "no", U: rcUser{ID: "alice-id", Username: "alice"}})
	if a := receive(t, ch); a.QuestionID != "q_1" || a.Text != "no" {
		t.Fatalf("answer %+v", a)
	}
	// A thread under someone else's message is not an answer.
	f.mu.Lock()
	f.messages["x1"] = rcMessage{ID: "x1", RID: "dm-alice", Msg: "`phei q_1`", U: rcUser{ID: "alice-id", Username: "alice"}}
	f.mu.Unlock()
	f.push(rcMessage{ID: "u2", RID: "dm-alice", TMID: "x1", Msg: "yes", U: rcUser{ID: "alice-id", Username: "alice"}})
	none(t, ch)

	// Close without knowing the question still marks it settled.
	if err := d.Close(context.Background(), ref, driver.Close{Outcome: driver.OutcomeExpired}); err != nil {
		t.Fatal(err)
	}
	contains(t, f.text(qmsg), "⌛ Nobody answered in time", "`phei q_1`")
}

func TestReconnects(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ch := f.listen(d)
	_, _ = d.Deliver(context.Background(), ask("q_1", driver.KindText))
	f.drop()
	eventually(t, "resubscribed", func() bool { return f.subscribed() >= 2 })
	f.push(rcMessage{ID: "u1", RID: "dm-alice", Msg: "after the reconnect", U: rcUser{ID: "alice-id", Username: "alice"}})
	if a := receive(t, ch); a.Text != "after the reconnect" {
		t.Fatalf("answer %+v", a)
	}
}

func TestBadToken(t *testing.T) {
	f := newFake(t)
	d := &Driver{HTTP: f.srv.Client()}
	if err := d.Configure(context.Background(), f.config("wrong")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Deliver(context.Background(), ask("q_1", driver.KindText)); err == nil || !strings.Contains(err.Error(), "You must be logged in") {
		t.Fatalf("deliver with a bad token: %v", err)
	}
	if err := (&Driver{}).Configure(context.Background(), json.RawMessage(`{"server_url":"x"}`)); err == nil {
		t.Fatal("configured without credentials")
	}
}

// A username can change hands, a user id cannot: an address "id:<user id>"
// reaches that user, and their replies carry the id, whatever they are
// called now.
func TestAddressByUserID(t *testing.T) {
	f := newFake(t)
	d := f.driver()
	ctx := context.Background()
	ch := f.listen(d)
	q := ask("q_1", driver.KindConfirm)
	q.Recipient = "id:alice-id"
	ref, err := d.Deliver(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if dm := f.requests("/api/v1/dm.create"); len(dm) != 1 || dm[0].Body["username"] != "alice" {
		t.Fatalf("dm: %+v", dm)
	}
	qmsg := strings.Split(ref, "|")[1]

	// alice renamed herself: her reply still names her by id.
	f.push(rcMessage{ID: "u1", RID: "dm-alice", TMID: qmsg, Msg: "yes", U: rcUser{ID: "alice-id", Username: "alice2"}})
	if a := receive(t, ch); a.Identity != "id:alice-id" {
		t.Fatalf("answer %+v", a)
	}
	// Someone else took the name alice, or one that looks like an id: not her.
	f.push(rcMessage{ID: "u2", RID: "dm-alice", TMID: qmsg, Msg: "no", U: rcUser{ID: "mallory-id", Username: "alice"}})
	if a := receive(t, ch); a.Identity != "alice" {
		t.Fatalf("answer %+v", a)
	}
	f.push(rcMessage{ID: "u3", RID: "dm-alice", TMID: qmsg, Msg: "no", U: rcUser{ID: "mallory-id", Username: "id:alice-id"}})
	if a := receive(t, ch); a.Identity != "" {
		t.Fatalf("answer %+v", a)
	}

	// An unknown id fails the delivery.
	q.Recipient, q.QuestionID = "id:nobody", "q_2"
	if _, err := d.Deliver(ctx, q); err == nil {
		t.Fatal("delivered to an unknown user id")
	}
}
