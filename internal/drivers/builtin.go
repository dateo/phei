// Package drivers holds the drivers compiled into phei.
package drivers

import (
	"context"
	"log/slog"

	"github.com/dateo/phei/pkg/driver"
)

// Inbox is the web inbox and the TUI. Both read the broker directly, so
// delivering is only bookkeeping; the ref is the run or question id.
type Inbox struct{ driver.Base }

func (Inbox) Describe(context.Context) (driver.Info, error) {
	return driver.Info{
		Name: "inbox",
		Capabilities: driver.Capabilities{
			Buttons: true, FreeText: true, Forms: true, EditInPlace: true, Inbound: true, Secure: true,
		},
	}, nil
}

func (Inbox) Deliver(_ context.Context, d driver.Delivery) (string, error) {
	if d.QuestionID != "" {
		return d.QuestionID, nil
	}
	return d.RunID, nil
}

// Log writes every delivery to the log; useful to see routing at work.
type Log struct {
	driver.Base
	Logger *slog.Logger
}

func (Log) Describe(context.Context) (driver.Info, error) {
	return driver.Info{Name: "log", Capabilities: driver.Capabilities{EditInPlace: true}}, nil
}

// redacted stands in the log for what a sensitive question must not show:
// its text, and its answer link, with which anyone could answer it.
const redacted = "[sensitive]"

func (l Log) Deliver(_ context.Context, d driver.Delivery) (string, error) {
	text, link := d.Text, d.AnswerURL
	if d.Sensitive {
		text, link = redacted, redacted
	}
	l.Logger.Info("deliver", "event", d.Event, "to", d.Recipient, "session", d.Session.ID,
		"agent", d.Session.Agent, "title", d.Title, "text", text, "kind", d.Kind, "answer_url", link)
	if d.QuestionID != "" {
		return d.QuestionID, nil
	}
	return d.RunID, nil
}

func (l Log) Update(_ context.Context, ref string, d driver.Delivery) error {
	text := d.Text
	if d.Sensitive {
		text = redacted
	}
	l.Logger.Info("update", "ref", ref, "event", d.Event, "percent", d.Percent, "text", text, "status", d.Status)
	return nil
}

func (l Log) Close(_ context.Context, ref string, c driver.Close) error {
	l.Logger.Info("close", "ref", ref, "outcome", c.Outcome, "by", c.AnsweredBy, "via", c.AnsweredVia)
	return nil
}
