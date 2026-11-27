// Command phei-driver-echo is the smallest phei driver plugin: it writes
// every delivery to stderr (phei logs it) and accepts answers on
// /inbound/echo/answer as {"questionId", "identity", "value"}.
//
// It trusts the identity it is sent, so it is a demo only: a real driver
// verifies its callbacks (Teams' bearer JWT, Slack's signing secret, ...).
//
//	go build -o plugins/phei-driver-echo ./examples/phei-driver-echo
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
	"gitlab.autonubil.net/czeumer/phei/pkg/sdk"
)

type echo struct {
	driver.Base
	prefix string
}

func (e *echo) Describe(context.Context) (driver.Info, error) {
	return driver.Info{
		Name:         "echo",
		Version:      "0.1.0",
		Capabilities: driver.Capabilities{Buttons: true, FreeText: true, Inbound: true},
	}, nil
}

func (e *echo) Configure(_ context.Context, config json.RawMessage) error {
	var c struct {
		Prefix string `json:"prefix"`
	}
	if err := json.Unmarshal(config, &c); err != nil {
		return err
	}
	e.prefix = c.Prefix
	return nil
}

func (e *echo) Deliver(_ context.Context, d driver.Delivery) (string, error) {
	fmt.Fprintf(os.Stderr, "%s%s to %s: %s %s\n", e.prefix, d.Event, d.Recipient, d.Title, d.Text)
	if d.QuestionID != "" {
		return d.QuestionID, nil
	}
	return d.RunID, nil
}

func (e *echo) HandleInbound(_ context.Context, req driver.InboundRequest) (driver.InboundResponse, error) {
	if req.Method != "POST" || req.Path != "/answer" {
		return driver.InboundResponse{Status: 404}, nil
	}
	var a driver.Answer
	if err := json.Unmarshal(req.Body, &a); err != nil {
		return driver.InboundResponse{Status: 400, Body: []byte(err.Error())}, nil
	}
	return driver.InboundResponse{Status: 202, Answers: []driver.Answer{a}}, nil
}

func main() { sdk.Serve(&echo{}) }
