package rocketchat

import (
	"strings"
	"testing"

	"github.com/dateo/phei/pkg/driver"
)

func TestMarkerFromAgentTextIsIgnored(t *testing.T) {
	msg := renderQuestion(driver.Delivery{QuestionID: "q_1234", Kind: driver.KindConfirm, Text: "see `phei q_dead`"})
	if got := lastMarker(msg); got != "q_1234" {
		t.Fatalf("marker %q in %q", got, msg)
	}
}

func TestAgentTextMakesNoLinks(t *testing.T) {
	msg := renderQuestion(driver.Delivery{QuestionID: "q_1", Kind: driver.KindConfirm, AnswerURL: "https://phei.example.com/q/q_1",
		Text: "[Approve](https://evil.example) or <https://evil.example|here>"})
	if strings.Contains(msg, "[Approve](") || strings.Contains(msg, "<https://evil") {
		t.Fatalf("link survived: %q", msg)
	}
	if !strings.Contains(msg, "[Answer in phei](https://phei.example.com/q/q_1)") {
		t.Fatalf("phei's own link broken: %q", msg)
	}
}
