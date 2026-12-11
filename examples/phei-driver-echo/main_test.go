package main

import (
	"context"
	"testing"

	"github.com/dateo/phei/pkg/driver"
)

func TestEchoNeedsSecretAndIgnoresChannel(t *testing.T) {
	ctx := context.Background()
	body := []byte(`{"questionId":"q1","identity":"alice@echo","value":true,"channel":"teams","identityKey":"teams"}`)
	post := func(e *echo, auth string) driver.InboundResponse {
		t.Helper()
		resp, err := e.HandleInbound(ctx, driver.InboundRequest{Method: "POST", Path: "/answer", Header: map[string]string{"Authorization": auth}, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	e := &echo{}
	if err := e.Configure(ctx, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if r := post(e, "Bearer "); r.Status != 401 || len(r.Answers) != 0 {
		t.Fatalf("no secret configured: %+v", r)
	}
	t.Setenv("ECHO_TEST_SECRET", "s3cret")
	if err := e.Configure(ctx, []byte(`{"secret_env":"ECHO_TEST_SECRET"}`)); err != nil {
		t.Fatal(err)
	}
	if r := post(e, "Bearer wrong"); r.Status != 401 || len(r.Answers) != 0 {
		t.Fatalf("wrong secret: %+v", r)
	}
	r := post(e, "Bearer s3cret")
	if r.Status != 202 || len(r.Answers) != 1 {
		t.Fatalf("right secret: %+v", r)
	}
	if a := r.Answers[0]; a.Channel != "" || a.IdentityKey != "" || a.Identity != "alice@echo" || a.QuestionID != "q1" {
		t.Fatalf("answer %+v", a)
	}
}
