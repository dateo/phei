package matrix

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/internal/plugins"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// The tests in this file and synapse_crypto_test.go run against a real
// homeserver. Start one with hack/matrix-synapse.sh; without
// PHEI_MATRIX_HOMESERVER they are skipped.

func homeserver(t *testing.T) (url, secret string) {
	t.Helper()
	url, secret = os.Getenv("PHEI_MATRIX_HOMESERVER"), os.Getenv("PHEI_MATRIX_REGISTRATION_SECRET")
	if url == "" || secret == "" {
		t.Skip("no homeserver: run eval \"$(hack/matrix-synapse.sh)\" first")
	}
	return url, secret
}

type account struct {
	user     id.UserID
	token    string
	password string
}

// register makes a fresh user with Synapse's shared-secret registration.
func register(t *testing.T, hs, secret, name string) account {
	t.Helper()
	name = fmt.Sprintf("%s%d", name, time.Now().UnixNano())
	password := "pw-" + name
	var nonce struct {
		Nonce string `json:"nonce"`
	}
	getJSON(t, http.MethodGet, hs+"/_synapse/admin/v1/register", nil, &nonce)
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(nonce.Nonce + "\x00" + name + "\x00" + password + "\x00notadmin"))
	var out struct {
		UserID      string `json:"user_id"`
		AccessToken string `json:"access_token"`
	}
	getJSON(t, http.MethodPost, hs+"/_synapse/admin/v1/register", map[string]any{
		"nonce": nonce.Nonce, "username": name, "password": password, "admin": false, "mac": hex.EncodeToString(mac.Sum(nil)),
	}, &out)
	return account{user: id.UserID(out.UserID), token: out.AccessToken, password: password}
}

func getJSON(t *testing.T, method, url string, body, out any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, url, rd)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: %s: %s", method, url, resp.Status, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
}

// person is someone on Matrix with an ordinary client: joins the DMs the
// bot invites them to and keeps every event others send.
type person struct {
	cli    *mautrix.Client
	mu     sync.Mutex
	events []*event.Event
}

func newPerson(t *testing.T, hs string, a account) *person {
	t.Helper()
	cli, err := mautrix.NewClient(hs, a.user, a.token)
	if err != nil {
		t.Fatal(err)
	}
	cli.StateStore = mautrix.NewMemoryStateStore()
	cli.Syncer.(*mautrix.DefaultSyncer).OnEvent(cli.StateStoreSyncHandler)
	return &person{cli: cli}
}

// start follows the person's rooms until the test ends.
func (p *person) start(t *testing.T) {
	t.Helper()
	syncer := p.cli.Syncer.(*mautrix.DefaultSyncer)
	syncer.OnEventType(event.StateMember, func(ctx context.Context, ev *event.Event) {
		if ev.StateKey != nil && id.UserID(*ev.StateKey) == p.cli.UserID && ev.Content.AsMember().Membership == event.MembershipInvite {
			if _, err := p.cli.JoinRoomByID(ctx, ev.RoomID); err != nil {
				t.Errorf("join: %v", err)
			}
		}
	})
	keep := func(_ context.Context, ev *event.Event) {
		if ev.Sender == p.cli.UserID {
			return
		}
		p.mu.Lock()
		p.events = append(p.events, ev)
		p.mu.Unlock()
	}
	syncer.OnEventType(event.EventMessage, keep)
	syncer.OnEventType(event.EventReaction, keep)
	syncer.OnEventType(event.EventRedaction, keep)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if err := p.cli.SyncWithContext(ctx); err != nil && ctx.Err() == nil {
				time.Sleep(100 * time.Millisecond)
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func (p *person) find(cond func(*event.Event) bool) *event.Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ev := range p.events {
		if cond(ev) {
			return ev
		}
	}
	return nil
}

// wait returns the first event that satisfies cond.
func (p *person) wait(t *testing.T, what string, cond func(*event.Event) bool) *event.Event {
	t.Helper()
	var ev *event.Event
	eventually(t, what, func() bool { ev = p.find(cond); return ev != nil })
	return ev
}

func body(ev *event.Event) string {
	if m := ev.Content.AsMessage(); m != nil && ev.Type == event.EventMessage {
		return m.Body
	}
	return ""
}

func isQuestion(qid string) func(*event.Event) bool {
	return func(ev *event.Event) bool {
		m := ev.Content.AsMessage()
		return ev.Type == event.EventMessage && m.RelatesTo == nil && strings.Contains(m.Body, "phei "+qid)
	}
}

func editOf(target id.EventID, text string) func(*event.Event) bool {
	return func(ev *event.Event) bool {
		m := ev.Content.AsMessage()
		return ev.Type == event.EventMessage && m.RelatesTo != nil && m.RelatesTo.Type == event.RelReplace &&
			m.RelatesTo.EventID == target && m.NewContent != nil && strings.Contains(m.NewContent.Body, text)
	}
}

func inThread(root id.EventID, text string) func(*event.Event) bool {
	return func(ev *event.Event) bool {
		m := ev.Content.AsMessage()
		return ev.Type == event.EventMessage && m.RelatesTo != nil && m.RelatesTo.Type == event.RelThread &&
			m.RelatesTo.EventID == root && strings.Contains(m.Body, text)
	}
}

func reactionOn(target id.EventID, key string) func(*event.Event) bool {
	return func(ev *event.Event) bool {
		r := ev.Content.AsReaction()
		return ev.Type == event.EventReaction && r.RelatesTo.EventID == target && r.RelatesTo.Key == key
	}
}

func redactionOf(target id.EventID) func(*event.Event) bool {
	return func(ev *event.Event) bool {
		if ev.Type != event.EventRedaction {
			return false
		}
		return ev.Redacts == target || ev.Content.AsRedaction().Redacts == target
	}
}

// replyInThread answers like Element does in a question's thread.
func (p *person) replyInThread(t *testing.T, room id.RoomID, root id.EventID, text string) id.EventID {
	t.Helper()
	resp, err := p.cli.SendMessageEvent(context.Background(), room, event.EventMessage, map[string]any{
		"msgtype": "m.text", "body": text,
		"m.relates_to": map[string]any{
			"rel_type": "m.thread", "event_id": root, "is_falling_back": true,
			"m.in_reply_to": map[string]any{"event_id": root},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp.EventID
}

// write sends a message straight into the room, outside any thread.
func (p *person) write(t *testing.T, room id.RoomID, text string) id.EventID {
	t.Helper()
	resp, err := p.cli.SendText(context.Background(), room, text)
	if err != nil {
		t.Fatal(err)
	}
	return resp.EventID
}

// replyTo is the bot's reply to target saying text.
func replyTo(target id.EventID, text string) func(*event.Event) bool {
	return func(ev *event.Event) bool {
		m := ev.Content.AsMessage()
		return ev.Type == event.EventMessage && m != nil && m.RelatesTo != nil && m.RelatesTo.InReplyTo != nil &&
			m.RelatesTo.InReplyTo.EventID == target && strings.Contains(m.Body, text)
	}
}

func (p *person) react(t *testing.T, room id.RoomID, target id.EventID, key string) {
	t.Helper()
	if _, err := p.cli.SendReaction(context.Background(), room, target, key); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not in time", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// startPhei runs the real plugin binary, built with tags, under phei's
// plugin host, for one user alice on Matrix.
func startPhei(t *testing.T, tags string, drv map[string]any, alice id.UserID) (*broker.Broker, driver.Info) {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the plugin")
	}
	dir := t.TempDir()
	args := []string{"build"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	args = append(args, "-o", filepath.Join(dir, "phei-driver-matrix"), "gitlab.autonubil.net/czeumer/phei/cmd/phei-driver-matrix")
	if out, err := exec.Command("go", args...).CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cfg := &config.Config{
		PluginDir: dir,
		Defaults:  config.Defaults{AskTimeout: time.Hour, ProgressInterval: time.Millisecond},
		Users: []config.User{{
			ID: "alice", Addresses: map[string]string{"matrix": string(alice)},
			Routes: []config.Route{{Driver: "matrix"}},
		}},
		Drivers: map[string]any{"matrix": drv},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var b *broker.Broker
	host := plugins.New(cfg, log, func(ctx context.Context, name string, a driver.Answer) driver.AnswerResult {
		return b.AnswerResult(ctx, name, a)
	})
	t.Cleanup(host.Close)
	b = broker.New(cfg, host, nil, log)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	_, info, ok := host.Get("matrix")
	if !ok {
		t.Fatal("matrix plugin not loaded")
	}
	return b, info
}

// TestSynapseThroughPhei runs phei with the plugin against a real
// homeserver, without encryption: the question arrives as a DM with
// reactions to click, a reply phei cannot read gets the reason in the
// thread, a reaction answers, and the question then shows the outcome.
func TestSynapseThroughPhei(t *testing.T) {
	hs, secret := homeserver(t)
	bot, aliceAcc := register(t, hs, secret, "phei"), register(t, hs, secret, "alice")
	alice := newPerson(t, hs, aliceAcc)
	alice.start(t)

	b, info := startPhei(t, "", map[string]any{"homeserver": hs, "user_id": string(bot.user), "access_token": bot.token}, aliceAcc.user)
	if info.Capabilities.Secure || !info.Capabilities.EditInPlace || info.Capabilities.Buttons {
		t.Fatalf("capabilities: %+v", info.Capabilities)
	}
	ctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude-code")

	q, err := b.Ask(ctx, "s1", broker.AskRequest{Prompt: "Which environment?", Options: []driver.Option{{ID: "stg", Label: "Staging"}, {ID: "prod", Label: "Production"}}})
	if err != nil {
		t.Fatal(err)
	}
	qev := alice.wait(t, "question", isQuestion(q.ID))
	if !strings.Contains(body(qev), "2. Production") || qev.Mautrix.WasEncrypted {
		t.Fatalf("question: %q", body(qev))
	}
	room := qev.RoomID
	one := alice.wait(t, "offered 1️⃣", reactionOn(qev.ID, "1️⃣"))
	two := alice.wait(t, "offered 2️⃣", reactionOn(qev.ID, "2️⃣"))

	// A reply phei cannot read: the reason, in the thread.
	alice.replyInThread(t, room, qev.ID, "the big one")
	alice.wait(t, "explanation", inThread(qev.ID, "2. Production"))

	// Alice clicks 2️⃣.
	alice.react(t, room, qev.ID, "2️⃣")
	got, _ := b.Await(ctx, "s1", q.ID, 30*time.Second)
	if got.Status != broker.StatusAnswered || got.Answer.Via != "matrix" || got.Answer.By != "alice" || string(got.Answer.Value) != `"prod"` {
		t.Fatalf("question: %+v %+v", got, got.Answer)
	}
	alice.wait(t, "settled question", editOf(qev.ID, "✅ Answered by alice via matrix: Production"))
	alice.wait(t, "1️⃣ withdrawn", redactionOf(one.ID))
	alice.wait(t, "2️⃣ withdrawn", redactionOf(two.ID))

	// A yes/no question answered with a typed reply gets a ✅ on the reply.
	q2, _ := b.Ask(ctx, "s1", broker.AskRequest{Prompt: "Deploy now?", Kind: driver.KindConfirm})
	q2ev := alice.wait(t, "second question", isQuestion(q2.ID))
	alice.wait(t, "offered 👍", reactionOn(q2ev.ID, "👍"))
	reply := alice.replyInThread(t, room, q2ev.ID, "yes")
	got, _ = b.Await(ctx, "s1", q2.ID, 30*time.Second)
	if got.Status != broker.StatusAnswered || string(got.Answer.Value) != "true" {
		t.Fatalf("confirm: %+v %+v", got, got.Answer)
	}
	alice.wait(t, "✅ on the reply", reactionOn(reply, "✅"))
	if q2ev.RoomID != room {
		t.Fatalf("a second DM: %s and %s", room, q2ev.RoomID)
	}

	// A run is one message, edited as it goes.
	run, err := b.StartRun(ctx, "s1", "Deploy", "rolling out", "")
	if err != nil {
		t.Fatal(err)
	}
	rev := alice.wait(t, "run", func(ev *event.Event) bool {
		return strings.Contains(body(ev), "Deploy") && strings.Contains(body(ev), "Running")
	})
	stop := alice.wait(t, "offered ⏹", reactionOn(rev.ID, reactStop))
	status := alice.wait(t, "offered 🔄", reactionOn(rev.ID, reactStatus))

	// The back-channel from Matrix: a reply in the run's thread is a prompt,
	// 🔄 asks for the status, !stop stops; the agent gets them in order.
	prompt := alice.replyInThread(t, room, rev.ID, "also run the migrations")
	alice.wait(t, "✅ on the prompt", reactionOn(prompt, "✅"))
	alice.react(t, room, rev.ID, reactStatus)
	alice.wait(t, "status note", inThread(rev.ID, "Asked the agent for its status"))
	alice.replyInThread(t, room, rev.ID, "!stop")
	var msgs []broker.Message
	eventually(t, "messages for the agent", func() bool {
		msgs = append(msgs, b.TakeMessages("s1", run.ID)...)
		return len(msgs) >= 3
	})
	if msgs[0].Kind != "prompt" || msgs[0].Text != "also run the migrations" || msgs[1].Kind != "status" || msgs[2].Kind != "stop" || msgs[0].From != "alice" {
		t.Fatalf("the agent got %+v", msgs)
	}

	// Straight into the DM: with no question open and one run active, a
	// message is for that run's agent, and so is !status.
	direct := alice.write(t, room, "check the logs too")
	alice.wait(t, "✅ on the direct prompt", reactionOn(direct, "✅"))
	alice.write(t, room, "!status")
	msgs = nil
	eventually(t, "direct messages for the agent", func() bool {
		msgs = append(msgs, b.TakeMessages("s1", run.ID)...)
		return len(msgs) >= 2
	})
	if msgs[0].Kind != "prompt" || msgs[0].Text != "check the logs too" || msgs[1].Kind != "status" {
		t.Fatalf("the agent got %+v", msgs)
	}

	// With two runs active, the bot asks which one is meant.
	run2, err := b.StartRun(ctx, "s1", "Backup", "", "")
	if err != nil {
		t.Fatal(err)
	}
	r2ev := alice.wait(t, "second run", func(ev *event.Event) bool { return strings.Contains(body(ev), "Backup") })
	alice.wait(t, "offered ⏹ on the second run", reactionOn(r2ev.ID, reactStop))
	which := alice.write(t, room, "!stop")
	alice.wait(t, "asks for the run", replyTo(which, "Several agents are running"))
	if got := append(b.TakeMessages("s1", run.ID), b.TakeMessages("s1", run2.ID)...); len(got) != 0 {
		t.Fatalf("an agent got a message meant for another: %+v", got)
	}
	if _, err := b.EndRun(ctx, "s1", run2.ID, "success", ""); err != nil {
		t.Fatal(err)
	}
	alice.wait(t, "second run done", editOf(r2ev.ID, "✅ Done"))

	if _, err := b.EndRun(ctx, "s1", run.ID, "success", "all green"); err != nil {
		t.Fatal(err)
	}
	alice.wait(t, "run done", editOf(rev.ID, "✅ Done"))
	alice.wait(t, "⏹ withdrawn", redactionOf(stop.ID))
	alice.wait(t, "🔄 withdrawn", redactionOf(status.ID))
	late := alice.replyInThread(t, room, rev.ID, "one more thing")
	alice.wait(t, "an ended run takes nothing", replyTo(late, "has ended"))
	idle := alice.write(t, room, "anyone there?")
	alice.wait(t, "nothing to talk to", replyTo(idle, "no agent is running"))

	// Alice leaves the DM: the next question comes in a new one.
	if _, err := alice.cli.LeaveRoom(ctx, room); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second) // for the bot to see her go
	q3, _ := b.Ask(ctx, "s1", broker.AskRequest{Prompt: "Still there?", Kind: driver.KindConfirm})
	if q3ev := alice.wait(t, "question in a new DM", isQuestion(q3.ID)); q3ev.RoomID == room {
		t.Fatal("the question went to the room alice left")
	}
}
