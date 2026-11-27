package broker

import (
	"context"
	"strings"
	"testing"

	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
)

// TestCommandsFromAChannel: a person can stop, prompt or ask the agent
// behind their run for its status from a chat channel; nobody else can,
// and an ended run takes nothing.
func TestCommandsFromAChannel(t *testing.T) {
	b, _ := setup(t)
	ctx := context.Background()
	_, _ = b.OpenSession("s1", "alice", "claude")
	_, _ = b.OpenSession("s2", "bob", "codex")
	run, err := b.StartRun(ctx, "s1", "Deploy", "", "")
	if err != nil {
		t.Fatal(err)
	}
	bobs, _ := b.StartRun(ctx, "s2", "Other", "", "")
	alice := func(cmd, text, run string) driver.AnswerResult {
		return b.AnswerResult(ctx, "chat", driver.Answer{Identity: "U-ALICE", Command: cmd, Text: text, RunID: run})
	}

	for _, c := range []struct{ cmd, text string }{
		{driver.CommandPrompt, "  also run the tests  "},
		{driver.CommandStatus, ""},
		{driver.CommandStop, ""},
	} {
		if res := alice(c.cmd, c.text, run.ID); !res.Accepted || res.Status != "sent" {
			t.Fatalf("%s: %+v", c.cmd, res)
		}
	}
	got := b.TakeMessages("s1", run.ID)
	if len(got) != 3 || got[0].Kind != "prompt" || got[0].Text != "also run the tests" || got[1].Kind != "status" || got[2].Kind != "stop" || got[0].RunID != run.ID {
		t.Fatalf("the agent got %+v", got)
	}

	refused := func(what string, res driver.AnswerResult, want string) {
		t.Helper()
		if res.Accepted || !strings.Contains(res.Error, want) {
			t.Fatalf("%s: %+v (want an error about %q)", what, res, want)
		}
	}
	refused("a stranger", b.AnswerResult(ctx, "chat", driver.Answer{Identity: "U-MALLORY", Command: "stop", RunID: run.ID}), "only the person")
	refused("alice on bob's run", alice("stop", "", bobs.ID), "only the person")
	refused("an unknown run", alice("stop", "", "r_nope"), "only the person")
	refused("no run", alice("stop", "", ""), "needs its run")
	refused("an empty prompt", alice("prompt", "  ", run.ID), "a prompt needs text")
	refused("an unknown command", alice("dance", "", run.ID), "stop, prompt or status")
	if len(b.TakeMessages("s2", bobs.ID)) != 0 {
		t.Fatal("bob's agent got a message from alice")
	}

	if _, err := b.EndRun(ctx, "s1", run.ID, "success", "done"); err != nil {
		t.Fatal(err)
	}
	res := alice("prompt", "one more thing", run.ID)
	refused("an ended run", res, "has ended")
	if res.Status != "ended" {
		t.Fatalf("status: %+v", res)
	}
}
