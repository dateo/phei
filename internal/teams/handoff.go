package teams

import (
	"fmt"
	"slices"
	"strings"
)

// Handoffs between agents as structured artifacts, not conversation
// (dateo/marathon#110): a task can carry a spec (what to do and when it is
// done) and its result a report (what was done, where, and the check that
// proves it). The leader reads the report, not the worker's transcript; the
// free-text instructions and result stay for tasks without them, and both
// are also rendered into them so every reader sees the same text.

// TaskSpec is what a task asks for.
type TaskSpec struct {
	Goal        string   `json:"goal"`
	Scope       []string `json:"scope,omitempty"`       // repositories, folders, files
	Constraints []string `json:"constraints,omitempty"` // what not to do, limits to keep
	DoneWhen    string   `json:"doneWhen"`              // a check anyone can run
	Inputs      []string `json:"inputs,omitempty"`      // links, artifacts, earlier results
	// Kind and Risk say what the task is, for a playbook's rules (TaskKinds,
	// TaskRisks); the leader sets them.
	Kind string `json:"kind,omitempty"`
	Risk string `json:"risk,omitempty"`
}

// TaskReport is what a finished task reports.
type TaskReport struct {
	Summary       string   `json:"summary"`
	Branch        string   `json:"branch,omitempty"`
	Commit        string   `json:"commit,omitempty"`
	Changed       []string `json:"changed,omitempty"`  // what changed, one line each
	Verified      string   `json:"verified,omitempty"` // the check that was run
	Evidence      string   `json:"evidence,omitempty"` // its output, trimmed
	OpenQuestions []string `json:"openQuestions,omitempty"`
}

// Limits keep a handoff small enough to read and to store.
const (
	handoffItems    = 20
	handoffLine     = 500
	handoffText     = 4000
	handoffEvidence = 2000
)

func cleanLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) > max {
		s = strings.TrimSpace(s[:max]) + "…"
	}
	return s
}

func cleanList(name string, in []string) ([]string, error) {
	var out []string
	for _, s := range in {
		if s = cleanLine(s, handoffLine); s != "" {
			out = append(out, s)
		}
	}
	if len(out) > handoffItems {
		return nil, fmt.Errorf("%w: %s has at most %d items", ErrInvalid, name, handoffItems)
	}
	return out, nil
}

// clean checks a spec: it needs a goal and a done condition.
func (s *TaskSpec) clean() (*TaskSpec, error) {
	if s == nil {
		return nil, nil
	}
	out := &TaskSpec{Goal: cleanLine(s.Goal, handoffText), DoneWhen: cleanLine(s.DoneWhen, handoffLine),
		Kind: strings.TrimSpace(s.Kind), Risk: strings.TrimSpace(s.Risk)}
	if out.Goal == "" || out.DoneWhen == "" {
		return nil, fmt.Errorf("%w: a spec needs a goal and done_when (a check anyone can run)", ErrInvalid)
	}
	if out.Kind != "" && !slices.Contains(TaskKinds, out.Kind) {
		return nil, fmt.Errorf("%w: kind is one of %s", ErrInvalid, strings.Join(TaskKinds, ", "))
	}
	if out.Risk != "" && !slices.Contains(TaskRisks, out.Risk) {
		return nil, fmt.Errorf("%w: risk is one of %s", ErrInvalid, strings.Join(TaskRisks, ", "))
	}
	var err error
	if out.Scope, err = cleanList("scope", s.Scope); err != nil {
		return nil, err
	}
	if out.Constraints, err = cleanList("constraints", s.Constraints); err != nil {
		return nil, err
	}
	if out.Inputs, err = cleanList("inputs", s.Inputs); err != nil {
		return nil, err
	}
	return out, nil
}

// clean checks a report for a task with spec (nil: none): it needs a summary,
// and a done task with a done condition needs the check that was run.
func (r *TaskReport) clean(done bool, spec *TaskSpec) (*TaskReport, error) {
	if r == nil {
		return nil, nil
	}
	out := &TaskReport{Summary: cleanLine(r.Summary, handoffText), Branch: cleanLine(r.Branch, handoffLine),
		Commit: cleanLine(r.Commit, handoffLine), Verified: cleanLine(r.Verified, handoffLine), Evidence: cleanLine(r.Evidence, handoffEvidence)}
	if out.Summary == "" {
		return nil, fmt.Errorf("%w: a report needs a summary (what was done, or why it failed)", ErrInvalid)
	}
	if done && spec != nil && out.Verified == "" {
		return nil, fmt.Errorf("%w: the task is done when %q: say in verified which check you ran (and its output in evidence)", ErrInvalid, spec.DoneWhen)
	}
	var err error
	if out.Changed, err = cleanList("changed", r.Changed); err != nil {
		return nil, err
	}
	if out.OpenQuestions, err = cleanList("open_questions", r.OpenQuestions); err != nil {
		return nil, err
	}
	return out, nil
}

func listText(b *strings.Builder, head string, items []string) {
	if len(items) == 0 {
		return
	}
	b.WriteString(head + ":\n")
	for _, s := range items {
		b.WriteString("- " + s + "\n")
	}
}

// Text renders a spec as instructions.
func (s *TaskSpec) Text() string {
	var b strings.Builder
	b.WriteString("Goal: " + s.Goal + "\n")
	if s.Kind != "" || s.Risk != "" {
		b.WriteString("Kind: " + strings.TrimPrefix(strings.TrimSuffix(s.Kind+", risk "+s.Risk, ", risk "), ", ") + "\n")
	}
	listText(&b, "Scope", s.Scope)
	listText(&b, "Constraints", s.Constraints)
	listText(&b, "Inputs", s.Inputs)
	b.WriteString("Done when: " + s.DoneWhen)
	return b.String()
}

// Text renders a report as a result.
func (r *TaskReport) Text() string {
	var b strings.Builder
	b.WriteString(r.Summary + "\n")
	if r.Branch != "" || r.Commit != "" {
		b.WriteString("Where: " + strings.TrimSpace(strings.Join([]string{r.Branch, r.Commit}, " ")) + "\n")
	}
	listText(&b, "Changed", r.Changed)
	if r.Verified != "" {
		b.WriteString("Verified: " + r.Verified + "\n")
	}
	if r.Evidence != "" {
		b.WriteString("Evidence:\n" + r.Evidence + "\n")
	}
	listText(&b, "Open questions", r.OpenQuestions)
	return strings.TrimSpace(b.String())
}

// instructionsWith joins free-text instructions and a spec's text.
func instructionsWith(instructions string, spec *TaskSpec) string {
	if spec == nil {
		return instructions
	}
	if instructions == "" {
		return spec.Text()
	}
	return instructions + "\n\n" + spec.Text()
}
