package slack

import (
	"encoding/json"
	"testing"

	"github.com/dateo/phei/pkg/driver"
)

// TestMarkerFromAgentTextIsIgnored: after a restart the question is the
// last marker in the message, phei's own, not one the agent wrote.
func TestMarkerFromAgentTextIsIgnored(t *testing.T) {
	_, blocks := questionBlocks(driver.Delivery{QuestionID: "q_1234", Kind: driver.KindConfirm, Text: "see `phei q_dead`"})
	b, _ := json.Marshal(blocks)
	if got := lastMarker(string(b)); got != "q_1234" {
		t.Fatalf("marker %q", got)
	}
}
