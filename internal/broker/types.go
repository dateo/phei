package broker

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/dateo/phei/pkg/driver"
)

var (
	ErrNotFound  = errors.New("not found")
	ErrForbidden = errors.New("forbidden")
	ErrSettled   = errors.New("already settled")
	ErrInvalid   = errors.New("invalid answer")
)

// AgentName is what an agent may call itself through $PHEI_AGENT (the hook's
// "agent", the MCP header X-Phei-Agent): letters, digits, ".", "_", "-".
var AgentName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// Question states.
const (
	StatusPending   = "pending"
	StatusAnswered  = "answered"
	StatusExpired   = "expired"
	StatusCancelled = "cancelled"
)

// Run states; a run ends with the status its agent reports.
const (
	RunActive    = "active"
	RunSuccess   = "success"
	RunFailure   = "failure"
	RunCancelled = "cancelled"
	// RunAbandoned is a run whose session went away before it ended.
	RunAbandoned = "abandoned"
)

// Session is one agent connection. The principal is the security boundary:
// a session sees its own runs and questions, and a question can be awaited
// by any session of the same principal (an agent that reconnected).
type Session struct {
	ID        string    `json:"id"`
	Principal string    `json:"principal"`
	Agent     string    `json:"agent"`
	Started   time.Time `json:"started"`
	LastSeen  time.Time `json:"lastSeen"`
	Closed    bool      `json:"closed"`
}

// RunView is a run as clients see it.
type RunView struct {
	ID        string     `json:"id"`
	SessionID string     `json:"sessionId"`
	Agent     string     `json:"agent"`
	Principal string     `json:"principal"`
	Title     string     `json:"title"`
	Summary   string     `json:"summary,omitempty"`
	Message   string     `json:"message,omitempty"`
	Step      string     `json:"step,omitempty"`
	Percent   float64    `json:"percent"`
	Status    string     `json:"status"`
	Urgency   string     `json:"urgency"`
	Started   time.Time  `json:"started"`
	Updated   time.Time  `json:"updated"`
	Ended     *time.Time `json:"ended,omitempty"`
}

// AskRequest is what an agent asks.
type AskRequest struct {
	Prompt    string
	Kind      string
	Options   []driver.Option
	Schema    json.RawMessage
	Surface   json.RawMessage
	Default   json.RawMessage
	Timeout   time.Duration
	OnTimeout string // "default" or "fail"
	Urgency   string
	Sensitive bool
	// HoldFor is the session of a team leader to hold the question with:
	// phei delivers it to the human only when the leader forwards it (see
	// Release), or answers nothing if the leader does (AnswerAsAgent).
	HoldFor string
	// Source says who asks when it is not the agent itself: "turn" for a
	// client asking about a finished turn's open points (marathon).
	Source string
}

// Answer is a settled question's answer.
type Answer struct {
	Value json.RawMessage `json:"value"`
	// Comment is what the responder added in their own words, if anything.
	Comment   string    `json:"comment,omitempty"`
	By        string    `json:"by"`
	Via       string    `json:"via"`
	At        time.Time `json:"at"`
	Defaulted bool      `json:"defaulted,omitempty"`
}

// QuestionView is a question as clients see it.
// How a question's hold with a team leader ended (Hold.How).
const (
	HoldAnswered    = "answered"    // settled while held: by the leader, or the human anyway
	HoldForwarded   = "forwarded"   // the leader sent it on to the human
	HoldTimeout     = "timeout"     // the leader did not settle it in time
	HoldRestart     = "restart"     // phei restarted while it was held
	HoldUnreachable = "unreachable" // the leader could not be told of it
)

// Hold is the time a question waited with a team leader.
type Hold struct {
	By    string    `json:"by"` // the leader's session
	Since time.Time `json:"since"`
	Until time.Time `json:"until,omitzero"`
	How   string    `json:"how,omitempty"`
}

type QuestionView struct {
	ID        string          `json:"id"`
	SessionID string          `json:"sessionId"`
	Agent     string          `json:"agent"`
	Principal string          `json:"principal"`
	Prompt    string          `json:"prompt"`
	Kind      string          `json:"kind"`
	Options   []driver.Option `json:"options,omitempty"`
	Schema    json.RawMessage `json:"schema,omitempty"`
	Surface   json.RawMessage `json:"surface,omitempty"`
	Default   json.RawMessage `json:"default,omitempty"`
	Urgency   string          `json:"urgency"`
	Sensitive bool            `json:"sensitive,omitempty"`
	// HeldBy is the team leader's session the question waits with before it
	// goes to the human; "" once it went out.
	HeldBy string `json:"heldBy,omitempty"`
	// Hold is the question's time with the team leader, kept after it ended;
	// zero for a question that was never held.
	Hold Hold `json:"hold,omitzero"`
	// Source is AskRequest.Source: "" for an agent's own question.
	Source  string     `json:"source,omitempty"`
	Created time.Time  `json:"created"`
	Expires time.Time  `json:"expires"`
	Status  string     `json:"status"`
	Answer  *Answer    `json:"answer,omitempty"`
	Settled *time.Time `json:"settled,omitempty"`
}

// Event is pushed to a principal's subscribers (web inbox, TUI).
type Event struct {
	Type     string        `json:"type"`
	Run      *RunView      `json:"run,omitempty"`
	Question *QuestionView `json:"question,omitempty"`
	Message  *Message      `json:"message,omitempty"`
}

// Event types.
const (
	EvRunStarted      = "run.started"
	EvRunProgress     = "run.progress"
	EvRunEnded        = "run.ended"
	EvQuestionAsked   = "question.asked"
	EvQuestionSettled = "question.settled"
)

// delivery is a message phei placed on a channel.
type delivery struct {
	driver string
	ref    string
}
