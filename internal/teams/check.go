package teams

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dateo/phei/internal/broker"
)

// Checks of done tasks: a task reports the check it ran (TaskReport.Verified),
// and a spawner such as marathon runs its done_when again where the worker
// can't touch it and records what happened. phei keeps the result on the
// task and tells the delegator when the check failed, so "done" means more
// than the worker saying so.

// States of a check (TaskCheck.State).
const (
	CheckPass        = "pass"
	CheckFail        = "fail"
	CheckError       = "error"        // the check could not run: no checkout, a timeout, the sandbox failed
	CheckNotRunnable = "not_runnable" // done_when names no command to run
)

// checkTail is how much of a check's output a task keeps: its end.
const checkTail = 2000

// TaskCheck is the result of running a done task's done_when again.
type TaskCheck struct {
	State   string    `json:"state"`
	Command string    `json:"command,omitempty"`
	Commit  string    `json:"commit,omitempty"`
	Ran     time.Time `json:"ran"`
	Exit    int       `json:"exit"`
	Tail    string    `json:"tail,omitempty"` // the end of its output
}

// tailOf is the last n bytes of s, cut at a rune.
func tailOf(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

// RecordCheck keeps c on done task id of principal; a failed check tells the
// task's delegator. A new check replaces the one before.
func (m *Manager) RecordCheck(principal, id string, c TaskCheck) (Task, error) {
	switch c.State {
	case CheckPass, CheckFail, CheckError, CheckNotRunnable:
	default:
		return Task{}, fmt.Errorf("%w: state must be pass, fail, error or not_runnable", ErrInvalid)
	}
	c.Command = strings.TrimSpace(c.Command)
	if len(c.Command) > handoffLine {
		return Task{}, fmt.Errorf("%w: command over %d bytes", ErrInvalid, handoffLine)
	}
	c.Tail = tailOf(strings.TrimSpace(c.Tail), checkTail)
	if c.Ran.IsZero() {
		c.Ran = time.Now()
	}
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok || t.Principal != principal {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s", ErrNotFound, id)
	}
	if t.Status != TaskDone {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("%w: task %s is %s; only done tasks are checked", ErrInvalid, id, t.Status)
	}
	t.Check, t.Updated = &c, time.Now()
	m.saveTask(t)
	task := *t
	m.mu.Unlock()
	if c.State == CheckFail && task.From != "" {
		text := fmt.Sprintf("The check of done task %s (%s) failed when it was run again: `%s` exited %d", task.ID, task.Title, c.Command, c.Exit)
		if c.Commit != "" {
			text += " on commit " + c.Commit
		}
		if c.Tail != "" {
			text += ". The end of its output:\n" + tailOf(c.Tail, 600)
		}
		if t := m.team(task.TeamID); t.Playbook != nil && t.Playbook.Spec.Escalate.AfterFailures > 0 && task.SpawnAgent != "" {
			// The playbook tries failed work again: a failed check counts as a failure.
			m.tellLeader(task, text+m.reject(task.ID, "its check failed"))
			return m.Task(task.ID), nil
		}
		text += "\nLook at it before you build on the task, or delegate a fix."
		_, _ = m.b.SendAgentMessage(task.From, task.From, broker.AgentMessage{Kind: broker.MsgNote, TaskID: task.ID, Text: text})
	}
	return task, nil
}
