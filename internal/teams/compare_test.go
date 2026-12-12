package teams

import (
	"errors"
	"strings"
	"testing"
)

func TestSpawnCompareStartsTheTaskOncePerTier(t *testing.T) {
	_, m, _, f := spawnTeam(t, SpawnFree)
	spec := &TaskSpec{Goal: "Make go test pass.", DoneWhen: "go test ./... passes"}
	tasks, err := m.SpawnCompare("alice", "lead", "claude-2", "Fix the tests", "", []string{"small", "default"}, SpawnOpts{Spec: spec, Budget: 500000})
	if err != nil || len(tasks) != 2 {
		t.Fatalf("%+v %v", tasks, err)
	}
	a, b := tasks[0], tasks[1]
	if a.Compare == "" || a.Compare != b.Compare || a.ID == b.ID {
		t.Fatalf("not one comparison: %+v %+v", a, b)
	}
	if a.Tier != "small" || b.Tier != "" || a.Title != "Fix the tests [A: small]" || b.Title != "Fix the tests [B: default]" {
		t.Fatalf("tiers or titles: %+v %+v", a, b)
	}
	if a.Budget != 500000 || b.Budget != 500000 || a.Instructions != b.Instructions || !strings.Contains(a.Instructions, "Done when: go test ./... passes") {
		t.Fatalf("not the same task: %+v %+v", a, b)
	}
	eventually(t, "both spawned", func() bool { return len(f.calls()) == 2 })
	for _, c := range f.calls() {
		if c.Root != "/src/shop" || !strings.Contains(c.Prompt, "go test ./... passes") {
			t.Fatalf("request: %+v", c)
		}
	}
	if got := m.Task(a.ID).Compare; got != a.Compare {
		t.Fatalf("compare not kept: %q", got)
	}
}

func TestSpawnCompareRefusals(t *testing.T) {
	_, m, _, f := spawnTeam(t, SpawnFree) // Max 2
	spec := &TaskSpec{Goal: "g", DoneWhen: "it builds"}
	for name, c := range map[string]struct {
		tiers []string
		opts  SpawnOpts
		instr string
	}{
		"one tier":       {[]string{"small"}, SpawnOpts{Spec: spec}, ""},
		"twice the same": {[]string{"small", "small"}, SpawnOpts{Spec: spec}, ""},
		"unknown tier":   {[]string{"small", "huge"}, SpawnOpts{Spec: spec}, ""},
		"no done when":   {[]string{"small", "large"}, SpawnOpts{}, "Do it."},
		"escalation":     {[]string{"small", "large"}, SpawnOpts{Spec: spec, EscalatedFrom: "k1"}, ""},
		"no room":        {[]string{"small", "default", "large"}, SpawnOpts{Spec: spec}, ""},
	} {
		if _, err := m.SpawnCompare("alice", "lead", "claude-2", "T", c.instr, c.tiers, c.opts); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := m.SpawnCompare("alice", "lead", "claude-2", "T", "Do it.\n\nDone when: it builds", []string{"small", "large"}, SpawnOpts{}); err != nil {
		t.Fatalf("a Done when line should do: %v", err)
	}
	eventually(t, "spawned", func() bool { return len(f.calls()) == 2 })
	if _, err := m.SpawnCompare("alice", "other", "claude-2", "T", "", []string{"small", "large"}, SpawnOpts{Spec: spec}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("not the leader: %v", err)
	}
}
