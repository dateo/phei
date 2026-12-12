package teams

import (
	"fmt"
	"slices"
	"strings"
)

// A/B comparison (#112): the same task spawned once per configuration, each
// in its own worktree with the same Done-when check, so what a configuration
// costs and whether it got the task done can be compared side by side. The
// configurations are the model tiers (each a model and effort the stack maps).

// SpawnCompare spawns the task once per tier (2 or 3 different ones), all
// with the same new Compare id. The team needs a free place for each.
func (m *Manager) SpawnCompare(principal, sid, agent, title, instructions string, tiers []string, opts SpawnOpts) ([]Task, error) {
	seen := map[string]bool{}
	for i, tier := range tiers {
		tier = strings.TrimSpace(tier)
		if tier == "" {
			tier = TierDefault
		}
		if !slices.Contains(SpawnTiers, tier) || seen[tier] {
			return nil, fmt.Errorf("%w: compare_tiers are 2 or 3 different tiers of %s", ErrInvalid, strings.Join(SpawnTiers, ", "))
		}
		seen[tier], tiers[i] = true, tier
	}
	if len(tiers) < 2 || len(tiers) > len(SpawnTiers) {
		return nil, fmt.Errorf("%w: compare_tiers are 2 or 3 different tiers of %s", ErrInvalid, strings.Join(SpawnTiers, ", "))
	}
	if opts.EscalatedFrom != "" {
		return nil, fmt.Errorf("%w: a comparison does not retry a failed task (escalated_from)", ErrInvalid)
	}
	if (opts.Spec == nil || strings.TrimSpace(opts.Spec.DoneWhen) == "") && !strings.Contains(instructions, "Done when:") {
		return nil, fmt.Errorf("%w: a comparison needs a check both runs are judged by: spec.done_when, or a \"Done when:\" line", ErrInvalid)
	}
	if t, ok := m.TeamOf(sid); ok && t.Leader() == sid {
		policy := t.Spawn.withDefaults()
		m.mu.Lock()
		n := 0
		for _, other := range m.tasks {
			if other.TeamID == t.ID && unfinishedSpawn(other) {
				n++
			}
		}
		m.mu.Unlock()
		if n+len(tiers) > policy.Max {
			return nil, fmt.Errorf("%w: a comparison of %d needs %d free places; team %s has %d of %d spawned sessions unfinished",
				ErrInvalid, len(tiers), len(tiers), t.Name, n, policy.Max)
		}
	}
	opts.Compare = newID("c")
	var out []Task
	for i, tier := range tiers {
		o := opts
		o.Tier = tier
		task, err := m.Spawn(principal, sid, agent, fmt.Sprintf("%s [%c: %s]", strings.TrimSpace(title), 'A'+i, tier), instructions, o)
		if err != nil {
			for _, started := range out {
				_, _ = m.CancelSpawn(principal, sid, started.ID)
			}
			return nil, err
		}
		out = append(out, task)
	}
	return out, nil
}
