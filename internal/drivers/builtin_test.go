package drivers

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/dateo/phei/pkg/driver"
)

// TestLogRedactsSensitiveQuestions: the log shows neither the text of a
// sensitive question nor its answer link.
func TestLogRedactsSensitiveQuestions(t *testing.T) {
	var buf bytes.Buffer
	l := Log{Logger: slog.New(slog.NewTextHandler(&buf, nil))}
	d := driver.Delivery{Event: driver.EventAsk, QuestionID: "q_1", Text: "the db password is hunter2",
		AnswerURL: "https://phei.example/a/q_1?sig=abc", Sensitive: true}
	if _, err := l.Deliver(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if err := l.Update(context.Background(), "q_1", d); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); strings.Contains(got, "hunter2") || strings.Contains(got, "sig=abc") {
		t.Fatalf("log:\n%s", got)
	}
	buf.Reset()
	d.Sensitive = false
	_, _ = l.Deliver(context.Background(), d)
	if got := buf.String(); !strings.Contains(got, "hunter2") {
		t.Fatalf("plain question not logged:\n%s", got)
	}
}
