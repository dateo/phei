package microsoft

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/dateo/phei/pkg/driver"
)

func TestAgentTextMakesNoLinks(t *testing.T) {
	d := driver.Delivery{QuestionID: "q_1", Kind: driver.KindConfirm, Text: "[Approve](https://evil.example)",
		Session: driver.Session{Agent: "[bot](https://evil.example)"}}
	for name, c := range map[string]card{"question": questionCard(d), "settled": settledCard(&d, driver.Close{Outcome: driver.OutcomeCancelled}, nil)} {
		b, _ := json.Marshal(c)
		if strings.Contains(string(b), "](") {
			t.Errorf("%s: link survived: %s", name, b)
		}
	}
}

// TestOtherTenantsAreRefused: the Bot Connector signs for every tenant the
// bot is installed in; phei takes only its own.
func TestOtherTenantsAreRefused(t *testing.T) {
	f := newFake(t)
	d := f.driver(false)
	data := map[string]any{"phei": map[string]any{"q": "q_1", "k": "confirm"}, "v": true}
	for name, mod := range map[string]func(*activity){
		"other tenant":         func(a *activity) { a.Conversation.TenantID = "tenant-2" },
		"teams without tenant": func(a *activity) { a.Conversation.TenantID = "" },
		"outlook, other tenant": func(a *activity) {
			a.ChannelID, a.Conversation.TenantID = "outlook", ""
			a.ChannelData = json.RawMessage(`{"tenant":{"id":"tenant-2"}}`)
		},
	} {
		click := f.invoke("msteams", verbAnswer, data)
		mod(&click)
		resp, err := d.HandleInbound(context.Background(), f.inbound(click, f.token(nil)))
		if err != nil || resp.Status != http.StatusForbidden || len(resp.Answers) != 0 {
			t.Errorf("%s: status %d, %d answers, err %v", name, resp.Status, len(resp.Answers), err)
		}
	}
	click := f.invoke("msteams", verbAnswer, data)
	if resp, _ := d.HandleInbound(context.Background(), f.inbound(click, f.token(nil))); len(resp.Answers) != 1 {
		t.Fatalf("own tenant refused: %d", resp.Status)
	}
}
