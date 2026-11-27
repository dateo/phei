package microsoft

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"net/http"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

var session = driver.Session{ID: "s1", Agent: "claude-code", Principal: "alice"}

func confirmAsk(channel, recipient string) driver.Delivery {
	return driver.Delivery{
		Event: driver.EventAsk, QuestionID: "q_1", Session: session, Recipient: recipient, Channel: channel,
		Text: "Deploy 1.4.2 to prod?", Kind: driver.KindConfirm, AnswerURL: "https://phei.example.com/q/q_1?s=x",
	}
}

func TestTeamsDeliverUpdateClose(t *testing.T) {
	f := newFake(t)
	d := f.driver(false)
	ctx := context.Background()

	ref, err := d.Deliver(ctx, confirmAsk(ChannelTeams, testUser))
	if err != nil {
		t.Fatal(err)
	}
	conv := f.exact(http.MethodPost, "/teams/v3/conversations")
	if len(conv) < 1 || conv[0].Auth != "Bearer svc-token" {
		t.Fatalf("conversation not created with the bot's token: %+v", conv)
	}
	members := conv[0].Body["members"].([]any)
	tenant := conv[0].Body["channelData"].(map[string]any)["tenant"].(map[string]any)["id"]
	if members[0].(map[string]any)["id"] != testUser || tenant != testTenant || conv[0].Body["bot"].(map[string]any)["id"] != "28:"+testAppID {
		t.Fatalf("create conversation body: %v", conv[0].Body)
	}
	sent := f.requests(http.MethodPost, "/activities")
	if len(sent) != 1 {
		t.Fatalf("%d activities sent", len(sent))
	}
	body := cardText(sent[0].Body)
	for _, want := range []string{"Deploy 1.4.2 to prod?", "claude-code asks", `"verb":"answer"`, `"v":true`, `"title":"Open in phei"`, cardContentType} {
		if !strings.Contains(body, want) {
			t.Fatalf("card lacks %s: %s", want, body)
		}
	}
	if !strings.HasPrefix(ref, "teams|"+f.srv.URL+"/teams/|a:conv-1|act-1|q_1") {
		t.Fatalf("ref %q", ref)
	}

	// The conversation is reused.
	if _, err := d.Deliver(ctx, driver.Delivery{Event: driver.EventStart, RunID: "r_1", Session: session, Recipient: testUser, Channel: ChannelTeams, Title: "Release"}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.exact(http.MethodPost, "/teams/v3/conversations")); n != 1 {
		t.Fatalf("created %d conversations", n)
	}

	if err := d.Close(ctx, ref, driver.Close{Outcome: driver.OutcomeAnswered, AnsweredBy: "alice", AnsweredVia: "outlook", Value: json.RawMessage("true")}); err != nil {
		t.Fatal(err)
	}
	put := f.requests(http.MethodPut, "/activities/act-1")
	if len(put) != 1 || !strings.Contains(cardText(put[0].Body), "Answered by alice via outlook: Yes") {
		t.Fatalf("close did not update the card: %+v", put)
	}
}

func TestTeamsNeedsAnAddress(t *testing.T) {
	d := newFake(t).driver(false)
	if _, err := d.Deliver(context.Background(), confirmAsk(ChannelTeams, "")); err == nil {
		t.Fatal("delivered without a recipient")
	}
}

func TestInvokeAnswerIsDeferredUntilPheiDecides(t *testing.T) {
	f := newFake(t)
	d := f.driver(false)
	ctx := context.Background()
	if _, err := d.Deliver(ctx, confirmAsk(ChannelTeams, testUser)); err != nil {
		t.Fatal(err)
	}
	click := f.invoke("msteams", verbAnswer, map[string]any{"phei": map[string]any{"q": "q_1", "k": "confirm"}, "v": false})

	resp, err := d.HandleInbound(ctx, f.inbound(click, f.token(nil)))
	if err != nil {
		t.Fatal(err)
	}
	if resp.DeferToken == "" || len(resp.Answers) != 1 {
		t.Fatalf("response: %+v", resp)
	}
	a := resp.Answers[0]
	if a.QuestionID != "q_1" || a.Identity != testUser || a.IdentityKey != "teams" || a.Channel != "teams" || string(a.Value) != "false" {
		t.Fatalf("answer: %+v", a)
	}

	// phei took it.
	done, _ := d.CompleteInbound(ctx, resp.DeferToken, []driver.AnswerResult{{
		QuestionID: "q_1", Accepted: true, Status: "answered", AnsweredBy: "alice", AnsweredVia: "teams", Value: json.RawMessage("false"),
	}})
	if typ, v := invokeResult(t, done); typ != cardContentType || !strings.Contains(cardText(v), "Answered by alice via teams: No") {
		t.Fatalf("completion: %s %v", typ, v)
	}

	// Someone was faster elsewhere: the card says who.
	resp, _ = d.HandleInbound(ctx, f.inbound(click, f.token(nil)))
	done, _ = d.CompleteInbound(ctx, resp.DeferToken, []driver.AnswerResult{{
		QuestionID: "q_1", Status: "answered", AnsweredBy: "bob", AnsweredVia: "inbox", Value: json.RawMessage("true"), Error: "already settled",
	}})
	if _, v := invokeResult(t, done); !strings.Contains(cardText(v), "Answered by bob via inbox: Yes") {
		t.Fatalf("already answered: %v", v)
	}

	// Refused (a stranger): a message, the card stays.
	resp, _ = d.HandleInbound(ctx, f.inbound(click, f.token(nil)))
	done, _ = d.CompleteInbound(ctx, resp.DeferToken, []driver.AnswerResult{{QuestionID: "q_1", Status: "pending", Error: "forbidden"}})
	if typ, _ := invokeResult(t, done); typ != "application/vnd.microsoft.activity.message" {
		t.Fatalf("refusal type %s", typ)
	}
}

func TestInboundAuth(t *testing.T) {
	f := newFake(t)
	d := f.driver(false)
	click := f.invoke("msteams", verbAnswer, map[string]any{"phei": map[string]any{"q": "q_1", "k": "confirm"}, "v": true})
	other := newFake(t) // signs with a key the bot does not trust

	cases := map[string]string{
		"no token":         "",
		"wrong audience":   f.token(func(c jwt.MapClaims) { c["aud"] = "someone-else" }),
		"wrong issuer":     f.token(func(c jwt.MapClaims) { c["iss"] = "https://evil.example.com" }),
		"expired":          f.token(func(c jwt.MapClaims) { c["exp"] = 1 }),
		"other service":    f.token(func(c jwt.MapClaims) { c["serviceurl"] = "https://evil.example.com/" }),
		"untrusted key":    other.token(nil),
		"not a jwt at all": "abc.def.ghi",
	}
	for name, tok := range cases {
		resp, err := d.HandleInbound(context.Background(), f.inbound(click, tok))
		if err != nil || resp.Status != http.StatusUnauthorized || len(resp.Answers) != 0 {
			t.Errorf("%s: status %d, %d answers, err %v", name, resp.Status, len(resp.Answers), err)
		}
	}

	// A key endorsed for other channels only does not sign for this one.
	click.ChannelID = "skype"
	if resp, _ := d.HandleInbound(context.Background(), f.inbound(click, f.token(nil))); resp.Status != http.StatusUnauthorized {
		t.Errorf("unendorsed channel: status %d", resp.Status)
	}
}

func TestAnswerValues(t *testing.T) {
	cases := []struct {
		name string
		r    ref
		data map[string]any
		want string
	}{
		{"choice button", ref{Kind: "choice"}, map[string]any{"v": "prod"}, `"prod"`},
		{"choice set", ref{Kind: "choice"}, map[string]any{inChoice: "stg"}, `"stg"`},
		{"text", ref{Kind: "text"}, map[string]any{inText: "  blue-green "}, `"blue-green"`},
		{"form", ref{Kind: "form", Types: map[string]string{"version": "string", "replicas": "integer", "canary": "boolean"}},
			map[string]any{inField + "version": "1.4.2", inField + "replicas": "3", inField + "canary": "true"},
			`{"canary":true,"replicas":3,"version":"1.4.2"}`},
		{"form json", ref{Kind: "form"}, map[string]any{inJSON: `{"a":1}`}, `{"a":1}`},
	}
	for _, c := range cases {
		raw := map[string]json.RawMessage{}
		for k, v := range c.data {
			raw[k], _ = json.Marshal(v)
		}
		got, err := answerValue(c.r, raw)
		if err != nil || string(got) != c.want {
			t.Errorf("%s: got %s, %v; want %s", c.name, got, err, c.want)
		}
	}
	for name, data := range map[string]map[string]any{
		"empty text":  {inText: " "},
		"bad integer": {inField + "n": "three"},
		"no choice":   {},
	} {
		raw := map[string]json.RawMessage{}
		for k, v := range data {
			raw[k], _ = json.Marshal(v)
		}
		kind := map[string]string{"empty text": "text", "bad integer": "form", "no choice": "choice"}[name]
		if _, err := answerValue(ref{Kind: kind, Types: map[string]string{"n": "integer"}}, raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestOutlookActionableMessage(t *testing.T) {
	f := newFake(t)
	d := f.driver(true)
	ctx := context.Background()
	ask := confirmAsk(ChannelOutlook, "alice@example.com")
	ask.Text = "Deploy <b>1.4.2</b>?"
	ref, err := d.Deliver(ctx, ask)
	if err != nil {
		t.Fatal(err)
	}
	mails := f.requests(http.MethodPost, "/graph/v1.0/users/phei@example.com/sendMail")
	if len(mails) != 1 || mails[0].Auth != "Bearer svc-token" {
		t.Fatalf("mails: %+v", mails)
	}
	msg := mails[0].Body["message"].(map[string]any)
	html := msg["body"].(map[string]any)["content"].(string)
	to := msg["toRecipients"].([]any)[0].(map[string]any)["emailAddress"].(map[string]any)["address"]
	if to != "alice@example.com" || !strings.HasPrefix(msg["subject"].(string), "[phei] claude-code asks: Deploy") {
		t.Fatalf("mail: to %v, subject %v", to, msg["subject"])
	}
	for _, want := range []string{`<script type="application/adaptivecard+json">`, `"originator":"orig-1"`, `"verb":"refresh"`, "Deploy &lt;b&gt;1.4.2&lt;/b&gt;?", "Answer in phei"} {
		if !strings.Contains(html, want) {
			t.Fatalf("mail lacks %s:\n%s", want, html)
		}
	}
	if strings.Contains(html, "<b>1.4.2</b>") {
		t.Fatal("the prompt went into the mail unescaped")
	}

	// Opening the mail refreshes the card: still open, then settled.
	refresh := f.invoke("outlook", verbRefresh, map[string]any{"phei": map[string]any{"q": "q_1", "k": "confirm", "u": ask.AnswerURL}})
	resp, _ := d.HandleInbound(ctx, f.inbound(refresh, f.token(nil)))
	if _, v := invokeResult(t, resp); !strings.Contains(cardText(v), `"verb":"answer"`) || !strings.Contains(cardText(v), `"originator":"orig-1"`) {
		t.Fatalf("open question refresh: %v", v)
	}
	if err := d.Close(ctx, ref, driver.Close{Outcome: driver.OutcomeAnswered, AnsweredBy: "alice", AnsweredVia: "teams", Value: json.RawMessage("true")}); err != nil {
		t.Fatal(err)
	}
	resp, _ = d.HandleInbound(ctx, f.inbound(refresh, f.token(nil)))
	if _, v := invokeResult(t, resp); !strings.Contains(cardText(v), "Answered by alice via teams: Yes") || strings.Contains(cardText(v), `"verb":"answer"`) {
		t.Fatalf("settled refresh: %v", v)
	}

	// A click from Outlook is an outlook answer, matched on the Entra id.
	click := f.invoke("outlook", verbAnswer, map[string]any{"phei": map[string]any{"q": "q_1", "k": "confirm"}, "v": true})
	resp, _ = d.HandleInbound(ctx, f.inbound(click, f.token(nil)))
	if len(resp.Answers) != 1 || resp.Answers[0].Channel != "outlook" || resp.Answers[0].IdentityKey != "teams" {
		t.Fatalf("outlook click: %+v", resp.Answers)
	}
}

func TestOutlookNeedsASender(t *testing.T) {
	d := newFake(t).driver(false)
	if _, err := d.Deliver(context.Background(), confirmAsk(ChannelOutlook, "alice@example.com")); err == nil {
		t.Fatal("mailed without outlook.sender")
	}
}

func TestManifest(t *testing.T) {
	pkg, err := manifestZip(manifestInput{TeamsAppID: "app-1", AppID: "app-1", Developer: "dateo", Version: "1.0.0",
		Website: "https://example.com", Privacy: "https://example.com/p", Terms: "https://example.com/t"})
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(pkg), int64(len(pkg)))
	if err != nil {
		t.Fatal(err)
	}
	sizes := map[string]int{"color.png": 192, "outline.png": 32}
	for _, zf := range zr.File {
		rc, _ := zf.Open()
		if want, ok := sizes[zf.Name]; ok {
			img, err := png.Decode(rc)
			if err != nil || img.Bounds().Dx() != want || img.Bounds().Dy() != want {
				t.Fatalf("%s: %v %v", zf.Name, err, img.Bounds())
			}
			delete(sizes, zf.Name)
			continue
		}
		var m map[string]any
		if err := json.NewDecoder(rc).Decode(&m); err != nil {
			t.Fatal(err)
		}
		bot := m["bots"].([]any)[0].(map[string]any)
		if zf.Name != "manifest.json" || bot["botId"] != "app-1" || m["manifestVersion"] != "1.17" {
			t.Fatalf("manifest: %v", m)
		}
	}
	if len(sizes) != 0 {
		t.Fatalf("missing icons: %v", sizes)
	}
}
