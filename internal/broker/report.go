package broker

import (
	"context"
	"fmt"
	"strings"

	"github.com/dateo/phei/pkg/driver"
)

// Report sends a finished notice in one go: a run that starts and ends
// successfully at once, delivered like a run's end (one notification, not a
// start and an end). For reports a service sends on its own, such as the
// stack's weekly token summary.
func (b *Broker) Report(_ context.Context, sessionID, title, summary, urgency string) (RunView, error) {
	title, summary = strings.TrimSpace(title), strings.TrimSpace(summary)
	if title == "" || summary == "" {
		return RunView{}, fmt.Errorf("%w: a report needs a title and a summary", ErrInvalid)
	}
	b.mu.Lock()
	s, err := b.session(sessionID)
	if err != nil {
		b.mu.Unlock()
		return RunView{}, err
	}
	now := b.now()
	r := &run{RunView: RunView{
		ID: newID("r"), SessionID: s.ID, Agent: s.Agent, Principal: s.Principal,
		Title: title, Summary: summary, Status: RunSuccess, Urgency: normUrgency(urgency), Percent: 100,
		Started: now, Updated: now, Ended: &now,
	}}
	b.runs[r.ID] = r
	b.saveRun(r)
	view := r.RunView
	b.mu.Unlock()

	b.publish(view.Principal, Event{Type: EvRunEnded, Run: &view})
	d := b.runDelivery(view, driver.EventEnd)
	b.async(&r.out, func() {
		for _, rt := range b.runRoutes(view, driver.EventEnd, RunSuccess) {
			b.deliverRun(r, rt.Driver, d)
		}
	})
	return view, nil
}
