// Command phei-driver-echo is the smallest phei driver plugin: it writes
// every delivery to stderr (phei logs it) and accepts answers on
// /inbound/echo/answer as {"questionId", "identity", "value"}.
//
// Answers need "Authorization: Bearer <secret>", the secret being in the
// environment variable named by the config's secret_env; without one the
// plugin takes no answers. Whoever has the secret can answer as any echo
// address, so it is a demo only: a real driver verifies who is calling
// (Teams' bearer JWT, Slack's signing secret, ...).
//
//	go build -o plugins/phei-driver-echo ./examples/phei-driver-echo
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/dateo/phei/pkg/driver"
	"github.com/dateo/phei/pkg/sdk"
)

type echo struct {
	driver.Base
	prefix string
	secret string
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
		Prefix    string `json:"prefix"`
		SecretEnv string `json:"secret_env"`
	}
	if err := json.Unmarshal(config, &c); err != nil {
		return err
	}
	e.prefix = c.Prefix
	e.secret = ""
	if c.SecretEnv != "" {
		if e.secret = os.Getenv(c.SecretEnv); e.secret == "" {
			return fmt.Errorf("secret_env: %s is empty", c.SecretEnv)
		}
	}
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
	if e.secret == "" || subtle.ConstantTimeCompare([]byte(header(req.Header, "Authorization")), []byte("Bearer "+e.secret)) != 1 {
		return driver.InboundResponse{Status: 401}, nil
	}
	var a driver.Answer
	if err := json.Unmarshal(req.Body, &a); err != nil {
		return driver.InboundResponse{Status: 400, Body: []byte(err.Error())}, nil
	}
	// Only what the caller may say: the answer is on echo, never on a
	// channel or identity key it names.
	a = driver.Answer{QuestionID: a.QuestionID, Identity: a.Identity, Value: a.Value, Text: a.Text}
	return driver.InboundResponse{Status: 202, Answers: []driver.Answer{a}}, nil
}

// header looks name up in h whatever its case.
func header(h map[string]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func main() { sdk.Serve(&echo{}) }
