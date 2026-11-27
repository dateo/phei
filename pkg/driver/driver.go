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
}

// Close settles a delivery.
type Close struct {
	Outcome     string `json:"outcome"`
	AnsweredBy  string `json:"answeredBy,omitempty"`
	AnsweredVia string `json:"answeredVia,omitempty"`
}

// InboundRequest is an HTTP request phei received for the driver.
type InboundRequest struct {
	Method string            `json:"method"`
	Path   string            `json:"path"`
	Header map[string]string `json:"header"`
	Body   []byte            `json:"body"`
}

// InboundResponse is what phei writes back, plus any answers it carried.
type InboundResponse struct {
	Status  int               `json:"status"`
	Header  map[string]string `json:"header"`
	Body    []byte            `json:"body"`
	Answers []Answer          `json:"answers"`
}

// Answer is an answer a driver received. Identity is the responder on the
// driver's channel; phei maps it to a user and rejects strangers.
type Answer struct {
	QuestionID string          `json:"questionId"`
	Identity   string          `json:"identity"`
	Value      json.RawMessage `json:"value"`
}

// Driver is a channel.
type Driver interface {
	Describe(ctx context.Context) (Info, error)
	Configure(ctx context.Context, config json.RawMessage) error
	Deliver(ctx context.Context, d Delivery) (ref string, err error)
	Update(ctx context.Context, ref string, d Delivery) error
	Close(ctx context.Context, ref string, c Close) error
	HandleInbound(ctx context.Context, req InboundRequest) (InboundResponse, error)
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
