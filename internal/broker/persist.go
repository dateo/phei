package broker

import (
	"fmt"
	"time"

	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// Store keeps runs and questions across restarts. Sessions are not kept:
// an MCP session does not survive a restart, and a reconnecting agent of the
// same user picks its runs and questions up by id.
type Store interface {
	// Apply writes and deletes records in one transaction.
	Apply(runs []RunRecord, questions []QuestionRecord, deleteRuns, deleteQuestions []string) error
	Load() ([]RunRecord, []QuestionRecord, error)
	Close() error
}

// DeliveryRecord is a message phei placed on a channel.
type DeliveryRecord struct {
	Driver string `json:"driver"`
	Ref    string `json:"ref"`
}

// RunRecord is a run as stored.
type RunRecord struct {
	Run        RunView          `json:"run"`
	Deliveries []DeliveryRecord `json:"deliveries,omitempty"`
}

// QuestionRecord is a question as stored.
type QuestionRecord struct {
	Question   QuestionView     `json:"question"`
	OnTimeout  string           `json:"onTimeout"`
	Deliveries []DeliveryRecord `json:"deliveries,omitempty"`
}

func records(ds []delivery) []DeliveryRecord {
	var out []DeliveryRecord
	for _, d := range ds {
		out = append(out, DeliveryRecord{Driver: d.driver, Ref: d.ref})
	}
	return out
}

func deliveries(rs []DeliveryRecord) []delivery {
	var out []delivery
	for _, r := range rs {
		out = append(out, delivery{driver: r.Driver, ref: r.Ref})
	}
	return out
}

// saveOp is one change for the writer.
type saveOp struct {
	run            *RunRecord
	question       *QuestionRecord
	deleteRun      string
	deleteQuestion string
}

// saveRun queues r for the store. Called with b.mu held, so the writer sees
// changes in the order they were made.
func (b *Broker) saveRun(r *run) {
	if b.saves == nil {
		return
	}
	b.saves <- saveOp{run: &RunRecord{Run: r.RunView, Deliveries: records(r.deliveries)}}
}

// saveQuestion queues q for the store. Called with b.mu held.
func (b *Broker) saveQuestion(q *question) {
	if b.saves == nil {
		return
	}
	b.saves <- saveOp{question: &QuestionRecord{Question: q.QuestionView, OnTimeout: q.onTimeout, Deliveries: records(q.deliveries)}}
}

// writer applies queued changes, batching whatever piled up into one
// transaction and keeping only the latest version of each record.
func (b *Broker) writer(s Store, ch <-chan saveOp) {
	defer close(b.saved)
	for {
		op, ok := <-ch
		if !ok {
			return
		}
		ops := []saveOp{op}
		closed := false
	drain:
		for len(ops) < 512 {
			select {
			case op, ok := <-ch:
				if !ok {
					closed = true
					break drain
				}
				ops = append(ops, op)
			default:
				break drain
			}
		}
		b.apply(s, ops)
		if closed {
			return
		}
	}
}

func (b *Broker) apply(s Store, ops []saveOp) {
	runs := map[string]RunRecord{}
	questions := map[string]QuestionRecord{}
	var delRuns, delQuestions []string
	for _, op := range ops {
		switch {
		case op.run != nil:
			runs[op.run.Run.ID] = *op.run
		case op.question != nil:
			questions[op.question.Question.ID] = *op.question
		case op.deleteRun != "":
			delete(runs, op.deleteRun)
			delRuns = append(delRuns, op.deleteRun)
		case op.deleteQuestion != "":
			delete(questions, op.deleteQuestion)
			delQuestions = append(delQuestions, op.deleteQuestion)
		}
	}
	rs := make([]RunRecord, 0, len(runs))
	for _, r := range runs {
		rs = append(rs, r)
	}
	qs := make([]QuestionRecord, 0, len(questions))
	for _, q := range questions {
		qs = append(qs, q)
	}
	if err := s.Apply(rs, qs, delRuns, delQuestions); err != nil {
		b.log.Error("saving state failed", "err", err, "runs", len(rs), "questions", len(qs))
	}
}

// Restore loads what s holds, picks up open questions and active runs where
// they were, and keeps s up to date from then on. Call it once, after the
// drivers are loaded and before agents connect.
func (b *Broker) Restore(s Store) error {
	runs, questions, err := s.Load()
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}
	now := b.now()
	b.mu.Lock()
	if b.store != nil {
		b.mu.Unlock()
		return fmt.Errorf("a store is already attached")
	}
	var active []*run
	for _, rec := range runs {
		r := &run{RunView: rec.Run, deliveries: deliveries(rec.Deliveries)}
		b.runs[r.ID] = r
		if r.Status == RunActive {
			active = append(active, r)
		}
	}
	var pending []*question
	for _, rec := range questions {
		q := &question{QuestionView: rec.Question, deliveries: deliveries(rec.Deliveries), onTimeout: rec.OnTimeout, done: make(chan struct{})}
		if q.Status == StatusPending {
			pending = append(pending, q)
		} else {
			close(q.done)
		}
		b.questions[q.ID] = q
	}
	b.store = s
	b.saves = make(chan saveOp, 1024)
	b.saved = make(chan struct{})
	go b.writer(s, b.saves)
	b.mu.Unlock()

	for _, q := range pending {
		b.resume(q, now)
	}
	grace := b.cfg.Defaults.RunGrace
	for _, r := range active {
		time.AfterFunc(grace, func() { b.abandonIfIdle(r, now) })
	}
	b.log.Info("state restored", "runs", len(runs), "active_runs", len(active), "questions", len(questions), "open_questions", len(pending))
	return nil
}

// resume re-arms an open question's timeout and escalations; whatever came
// due while phei was down happens now.
func (b *Broker) resume(q *question, now time.Time) {
	b.mu.Lock()
	left := q.Expires.Sub(now)
	if left <= 0 {
		b.mu.Unlock()
		b.expire(q.ID)
		return
	}
	q.timers = append(q.timers, time.AfterFunc(left, func() { b.expire(q.ID) }))
	if q.HeldBy != "" {
		// The leader it waited with is gone with the restart: it goes out now.
		b.mu.Unlock()
		_, _ = b.Release(q.ID, "")
		return
	}
	lifetime := q.Expires.Sub(q.Created)
	view := q.QuestionView
	sent := map[string]bool{}
	for _, d := range q.deliveries {
		sent[d.driver] = true
	}
	b.mu.Unlock()

	later := b.matchRoutes(view.Principal, driver.EventAsk, "", view.Urgency,
		func(r config.Route) bool { return r.After > 0 && r.After < lifetime && !sent[r.Driver] })
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, rt := range later {
		due := max(q.Created.Add(rt.After).Sub(now), 0)
		q.timers = append(q.timers, time.AfterFunc(due, func() { b.escalate(q, rt.Driver) }))
	}
}

// abandonIfIdle ends a run restored at since whose agent never reported
// again.
func (b *Broker) abandonIfIdle(r *run, since time.Time) {
	b.mu.Lock()
	idle := r.Status == RunActive && !r.Updated.After(since)
	b.mu.Unlock()
	if idle {
		_ = b.finishRun(r, RunAbandoned, "the agent did not come back after phei restarted")
	}
}

// pruneLoop drops old state every hour until Close.
func (b *Broker) pruneLoop() {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-t.C:
			b.Prune()
		}
	}
}

// Prune drops answered questions, ended runs and closed sessions older than
// the retention. Open questions and active runs are never pruned.
func (b *Broker) Prune() {
	keep := b.cfg.Defaults.Retention
	if keep <= 0 {
		return
	}
	cutoff := b.now().Add(-keep)
	b.mu.Lock()
	defer b.mu.Unlock()
	var nr, nq int
	for id, r := range b.runs {
		if r.Ended != nil && r.Ended.Before(cutoff) {
			delete(b.runs, id)
			nr++
			if b.saves != nil {
				b.saves <- saveOp{deleteRun: id}
			}
		}
	}
	for id, q := range b.questions {
		if q.Settled != nil && q.Settled.Before(cutoff) {
			delete(b.questions, id)
			nq++
			if b.saves != nil {
				b.saves <- saveOp{deleteQuestion: id}
			}
		}
	}
	for id, s := range b.sessions {
		if s.Closed && s.LastSeen.Before(cutoff) {
			delete(b.sessions, id)
		}
	}
	if nr+nq > 0 {
		b.log.Info("pruned", "runs", nr, "questions", nq)
	}
}

// Close stops background work, writes what is queued and closes the store.
func (b *Broker) Close() error {
	var err error
	b.closeOnce.Do(func() {
		close(b.stop)
		// Let deliveries under way finish, so their refs are saved.
		for deadline := time.Now().Add(5 * time.Second); b.inflight.Load() > 0 && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
		b.mu.Lock()
		ch, s := b.saves, b.store
		b.saves = nil
		for _, q := range b.questions {
			for _, t := range q.timers {
				t.Stop()
			}
		}
		b.mu.Unlock()
		if ch == nil {
			return
		}
		close(ch)
		<-b.saved
		err = s.Close()
	})
	return err
}
