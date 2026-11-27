// Package driver is the interface every phei channel implements, built in or
// as a plugin. phei owns all state; a driver only turns a Delivery into a
// message on its channel and turns what comes back into an Answer.
package driver

import (
	"context"
	"encoding/json"
)

// Events a Delivery can carry.
const (
	EventStart    = "start"
	EventProgress = "progress"
	EventEnd      = "end"
	EventAsk      = "ask"
)

// Question kinds.
const (
	KindConfirm = "confirm"
	KindChoice  = "choice"
	KindText    = "text"
	KindForm    = "form"
)

// Outcomes a Close reports.
const (
	OutcomeAnswered  = "answered"
	OutcomeCancelled = "cancelled"
	OutcomeExpired   = "expired"
	OutcomeEnded     = "ended"
)

// Capabilities say what a channel can do; the router degrades what it sends
// to match.
type Capabilities struct {
	Buttons     bool `json:"buttons"`
	FreeText    bool `json:"freeText"`
	Forms       bool `json:"forms"`
	Threads     bool `json:"threads"`
	EditInPlace bool `json:"editInPlace"`
	Inbound     bool `json:"inbound"`
	Secure      bool `json:"secure"`
}

// Info describes a driver.
type Info struct {
	Name         string       `json:"name"`
	Version      string       `json:"version"`
	Capabilities Capabilities `json:"capabilities"`
	// Components are the A2UI component names the driver renders natively.
	Components []string `json:"components,omitempty"`
	// Channels are the driver names this plugin serves, each with its own
	// capabilities. Empty means one channel named Name.
	Channels []Channel `json:"channels,omitempty"`
}

// Channel is one of several channels a plugin serves.
type Channel struct {
	Name         string       `json:"name"`
	Capabilities Capabilities `json:"capabilities"`
	Components   []string     `json:"components,omitempty"`
}

// ChannelInfos returns the channels of info as Infos of their own, the way
// routes see them.
func (info Info) ChannelInfos() []Info {
	if len(info.Channels) == 0 {
		return []Info{info}
	}
	out := make([]Info, 0, len(info.Channels))
	for _, c := range info.Channels {
		out = append(out, Info{Name: c.Name, Version: info.Version, Capabilities: c.Capabilities, Components: c.Components})
	}
	return out
}

// Session identifies the agent session a delivery belongs to.
type Session struct {
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	Principal string `json:"principal"`
}

// Option is one choice of a choice question.
type Option struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Delivery is one notification or question for one recipient on one channel.
type Delivery struct {
	Event      string          `json:"event"`
	RunID      string          `json:"runId,omitempty"`
	QuestionID string          `json:"questionId,omitempty"`
	Session    Session         `json:"session"`
	Recipient  string          `json:"recipient"`
	Title      string          `json:"title,omitempty"`
	Text       string          `json:"text,omitempty"`
	Percent    float64         `json:"percent,omitempty"`
	Status     string          `json:"status,omitempty"`
	Urgency    string          `json:"urgency,omitempty"`
	Kind       string          `json:"kind,omitempty"`
	Options    []Option        `json:"options,omitempty"`
	Default    json.RawMessage `json:"default,omitempty"`
	Surface    json.RawMessage `json:"surface,omitempty"`
	AnswerURL  string          `json:"answerUrl,omitempty"`
	Sensitive  bool            `json:"sensitive,omitempty"`
	// Schema is the JSON Schema of a form answer, if the agent gave one.
	Schema json.RawMessage `json:"schema,omitempty"`
	// Channel is the driver name the delivery is for, which matters to a
	// plugin serving several channels.
	Channel string `json:"channel"`
}

// Close settles a delivery.
type Close struct {
	Outcome     string `json:"outcome"`
	AnsweredBy  string `json:"answeredBy,omitempty"`
	AnsweredVia string `json:"answeredVia,omitempty"`
	// Value is the answer, or the default taken on timeout.
	Value json.RawMessage `json:"value,omitempty"`
}

// InboundRequest is an HTTP request phei received for the driver.
type InboundRequest struct {
	Method string            `json:"method"`
	Path   string            `json:"path"`
	Header map[string]string `json:"header"`
	Body   []byte            `json:"body"`
	// Channel is the channel the request came in on.
	Channel string `json:"channel"`
}

// InboundResponse is what phei writes back, plus any answers it carried.
// With DeferToken set, phei applies the answers first and asks
// CompleteInbound for the response to write.
type InboundResponse struct {
	Status     int               `json:"status"`
	Header     map[string]string `json:"header"`
	Body       []byte            `json:"body"`
	Answers    []Answer          `json:"answers"`
	DeferToken string            `json:"deferToken,omitempty"`
}

// AnswerResult is how phei took an answer.
type AnswerResult struct {
	QuestionID string `json:"questionId"`
	Accepted   bool   `json:"accepted"`
	Error      string `json:"error,omitempty"`
	// Status is the question's status now; AnsweredBy and AnsweredVia say
	// who settled it, which may be someone else on another channel.
	Status      string          `json:"status,omitempty"`
	AnsweredBy  string          `json:"answeredBy,omitempty"`
	AnsweredVia string          `json:"answeredVia,omitempty"`
	Value       json.RawMessage `json:"value,omitempty"`
}

// Answer is an answer a driver received. phei maps Identity to a user by
// the users' addresses on IdentityKey (default: Channel) and rejects
// strangers.
type Answer struct {
	QuestionID string          `json:"questionId"`
	Identity   string          `json:"identity"`
	Value      json.RawMessage `json:"value"`
	// Channel is where it was given; empty means the plugin's name.
	Channel     string `json:"channel,omitempty"`
	IdentityKey string `json:"identityKey,omitempty"`
	// Token, on an answer from the Answers stream, has phei report how it
	// went through CompleteInbound(Token).
	Token string `json:"token,omitempty"`
	// Text is what the person typed, for channels without buttons; phei
	// reads it against the question (ParseTextAnswer) when Value is empty.
	Text string `json:"text,omitempty"`
	// Command, instead of an answer, is a message from the person for the
	// agent behind RunID over the back-channel: CommandStop, CommandPrompt
	// (Text is the prompt) or CommandStatus. QuestionID stays empty; phei
	// checks the sender owns the run, and reports how it went like for an
	// answer (Accepted, or Error).
	Command string `json:"command,omitempty"`
	RunID   string `json:"runId,omitempty"`
}

// Commands an Answer can carry instead of an answer.
const (
	CommandStop   = "stop"
	CommandPrompt = "prompt"
	CommandStatus = "status"
)

// Driver is a channel.
type Driver interface {
	Describe(ctx context.Context) (Info, error)
	Configure(ctx context.Context, config json.RawMessage) error
	Deliver(ctx context.Context, d Delivery) (ref string, err error)
	Update(ctx context.Context, ref string, d Delivery) error
	Close(ctx context.Context, ref string, c Close) error
	HandleInbound(ctx context.Context, req InboundRequest) (InboundResponse, error)
	// CompleteInbound gives the response to a deferred HandleInbound.
	CompleteInbound(ctx context.Context, token string, results []AnswerResult) (InboundResponse, error)
	// Answers streams answers the driver receives on its own connections.
	// A driver without any returns a nil channel.
	Answers(ctx context.Context) (<-chan Answer, error)
}

// Base implements the optional parts of Driver as no-ops, for embedding.
type Base struct{}

func (Base) Configure(context.Context, json.RawMessage) error { return nil }
func (Base) Update(context.Context, string, Delivery) error   { return nil }
func (Base) Close(context.Context, string, Close) error       { return nil }
func (Base) Answers(context.Context) (<-chan Answer, error)   { return nil, nil }
func (Base) HandleInbound(context.Context, InboundRequest) (InboundResponse, error) {
	return InboundResponse{Status: 404}, nil
}
func (Base) CompleteInbound(context.Context, string, []AnswerResult) (InboundResponse, error) {
	return InboundResponse{Status: 200}, nil
}
