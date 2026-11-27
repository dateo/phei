package broker

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// The back-channel: the human sends an agent session a message, and the
// agent receives it with its next phei tool call (MCP has no way to push
// into an agent's conversation).

// Message kinds.
const (
	// MsgStop asks the agent to stop as soon as it safely can.
	MsgStop = "stop"
	// MsgPrompt is a new instruction, as if the human typed it to the agent.
	MsgPrompt = "prompt"
	// MsgStatus asks the agent to report where it is.
	MsgStatus = "status"
)

// Message is one message from the human to an agent session.
type Message struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`
	Text      string     `json:"text,omitempty"`
	From      string     `json:"from"`
	SessionID string     `json:"sessionId"`
	RunID     string     `json:"runId,omitempty"`
	Created   time.Time  `json:"created"`
	Delivered *time.Time `json:"delivered,omitempty"`
}

// Event types of the back-channel.
const (
	EvMessageSent      = "message.sent"
	EvMessageDelivered = "message.delivered"
)

// maxPromptLen caps a prompt; it ends up in the agent's context.
const maxPromptLen = 8000

// SendMessage queues a message from principal for an agent: for a session,
// or for a run (and so its session). A message for a run also reaches a
// later session of the same user that reports on the run, such as an agent
// that reconnected after a phei restart.
func (b *Broker) SendMessage(principal, sessionID, runID, kind, text string) (Message, error) {
	switch kind {
	case MsgStop, MsgStatus:
	case MsgPrompt:
		text = strings.TrimSpace(text)
		if text == "" {
			return Message{}, fmt.Errorf("%w: a prompt needs text", ErrInvalid)
		}
		if len(text) > maxPromptLen {
			return Message{}, fmt.Errorf("%w: a prompt is at most %d characters", ErrInvalid, maxPromptLen)
		}
	default:
		return Message{}, fmt.Errorf("%w: kind must be stop, prompt or status", ErrInvalid)
	}
	b.mu.Lock()
	if runID != "" {
		r, ok := b.runs[runID]
		if !ok || r.Principal != principal {
			b.mu.Unlock()
			return Message{}, fmt.Errorf("%w: run %q", ErrNotFound, runID)
		}
		if r.Status != RunActive {
			b.mu.Unlock()
			return Message{}, fmt.Errorf("%w: run %s is %s", ErrSettled, runID, r.Status)
		}
		sessionID = r.SessionID
	}
	s, ok := b.sessions[sessionID]
	if runID == "" && (!ok || s.Principal != principal) {
		b.mu.Unlock()
		return Message{}, fmt.Errorf("%w: session %q", ErrNotFound, sessionID)
	}
	if runID == "" && s.Closed {
		b.mu.Unlock()
		return Message{}, fmt.Errorf("%w: the agent of session %s is no longer connected", ErrSettled, sessionID)
	}
	m := &Message{ID: newID("m"), Kind: kind, Text: text, From: principal, SessionID: sessionID, RunID: runID, Created: b.now()}
	b.messages = append(b.messages, m)
	// Keep a day of delivered messages for the record.
	cutoff := b.now().Add(-24 * time.Hour)
	b.messages = slices.DeleteFunc(b.messages, func(x *Message) bool { return x.Delivered != nil && x.Delivered.Before(cutoff) })
	view := *m
	b.mu.Unlock()
	b.publish(principal, Event{Type: EvMessageSent, Message: &view})
	return view, nil
}

// TakeMessages hands a session the messages waiting for it, and for runID
// if it reports on one, marking them delivered.
func (b *Broker) TakeMessages(sessionID, runID string) []Message {
	b.mu.Lock()
	s, ok := b.sessions[sessionID]
	if !ok {
		b.mu.Unlock()
		return nil
	}
	now := b.now()
	var out []Message
	for _, m := range b.messages {
		if m.Delivered != nil || m.From != s.Principal {
			continue
		}
		if m.SessionID == sessionID || (runID != "" && m.RunID == runID) {
			m.Delivered = &now
			out = append(out, *m)
		}
	}
	b.mu.Unlock()
	for i := range out {
		b.publish(out[i].From, Event{Type: EvMessageDelivered, Message: &out[i]})
	}
	return out
}

// Messages lists principal's messages of the last day, newest first.
func (b *Broker) Messages(principal string) []Message {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Message
	for _, m := range b.messages {
		if m.From == principal {
			out = append(out, *m)
		}
	}
	slices.SortFunc(out, func(a, c Message) int { return c.Created.Compare(a.Created) })
	return out
}
