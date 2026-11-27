// Package tui is phei's terminal inbox: the user's open questions, each
// drawn as an A2UI surface, and the work their agents report. It is a client
// of a phei server's inbox API, so it runs wherever the user is, and any
// number of them can be open at once.
package tui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"gitlab.autonubil.net/czeumer/phei/internal/broker"
)

// Run opens the TUI against the server at baseURL until the user quits.
func Run(ctx context.Context, baseURL, token string) error {
	c := &Client{BaseURL: strings.TrimSuffix(baseURL, "/"), Token: token, HTTP: &http.Client{Timeout: 15 * time.Second}}
	me, err := c.Me(ctx)
	if errors.Is(err, ErrUnauthorized) {
		return fmt.Errorf("%s: %w.\n"+
			"Check that its token_sha256 is under your user in the config that server was started with,\n"+
			"that the server was restarted since (it reads the config at start), and that no other phei\n"+
			"holds the port. `phei token check -c <config>` tells which user a token belongs to", baseURL, err)
	}
	// Any other error is the server being away: start anyway and connect
	// when it is back.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p := tea.NewProgram(newModel(ctx, c, me), tea.WithContext(ctx))
	go c.Events(ctx,
		func(ev broker.Event) { p.Send(eventMsg(ev)) },
		func(err error) { p.Send(connMsg{err}) })
	_, err = p.Run()
	return err
}

type (
	inboxMsg struct {
		inbox Inbox
		err   error
	}
	eventMsg    broker.Event
	connMsg     struct{ err error }
	meMsg       struct {
		me  Me
		err error
	}
	answeredMsg struct {
		id  string
		err error
	}
)

// entry is a question with its surface.
type entry struct {
	spec Spec
	form Form
	err  error
}

type model struct {
	ctx context.Context
	c   *Client
	me  Me

	inbox  Inbox
	forms  map[string]*entry
	cursor int
	// focused is true while keys go to the selected question's surface.
	focused bool

	status    string
	statusErr bool
	conn      error
	width     int
	height    int
}

func newModel(ctx context.Context, c *Client, me Me) *model {
	m := &model{ctx: ctx, c: c, me: me, forms: map[string]*entry{}, width: 80}
	if me.ID == "" {
		m.conn = errors.New("connecting")
	}
	return m
}

func (m *model) fetchMe() tea.Cmd {
	return func() tea.Msg {
		me, err := m.c.Me(m.ctx)
		return meMsg{me, err}
	}
}

func (m *model) Init() tea.Cmd { return m.fetch() }

func (m *model) fetch() tea.Cmd {
	return func() tea.Msg {
		in, err := m.c.Inbox(m.ctx)
		return inboxMsg{in, err}
	}
}

func (m *model) selected() (broker.QuestionView, *entry, bool) {
	if m.cursor < 0 || m.cursor >= len(m.inbox.Questions) {
		return broker.QuestionView{}, nil, false
	}
	q := m.inbox.Questions[m.cursor]
	return q, m.forms[q.ID], true
}

func (m *model) setStatus(err bool, format string, args ...any) {
	m.status, m.statusErr = fmt.Sprintf(format, args...), err
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		for _, e := range m.forms {
			if e.form != nil {
				e.form.SetSize(m.formWidth(), m.height)
			}
		}
		return m, nil

	case inboxMsg:
		if msg.err != nil {
			m.setStatus(true, "inbox: %v", msg.err)
			return m, nil
		}
		m.applyInbox(msg.inbox)
		return m, nil

	case eventMsg:
		if msg.Type == broker.EvQuestionSettled && msg.Question != nil && msg.Question.Answer != nil {
			if q, _, ok := m.selected(); ok && q.ID == msg.Question.ID && m.focused {
				m.setStatus(false, "answered via %s", msg.Question.Answer.Via)
			}
		}
		return m, m.fetch()

	case connMsg:
		m.conn = msg.err
		if msg.err == nil {
			// Catch up on anything missed while away.
			if m.me.ID == "" {
				return m, tea.Batch(m.fetch(), m.fetchMe())
			}
			return m, m.fetch()
		}
		return m, nil

	case meMsg:
		if msg.err == nil {
			m.me = msg.me
		}
		return m, nil

	case answeredMsg:
		if msg.err != nil {
			m.setStatus(true, "%v", msg.err)
		} else {
			m.setStatus(false, "answer sent")
			m.focused = false
		}
		return m, m.fetch()

	case tea.KeyPressMsg:
		return m.key(msg)
	}

	if it, ok := interaction(msg); ok {
		return m, m.interact(it)
	}
	// Anything else (a2tea's own messages) belongs to the open surface.
	if _, e, ok := m.selected(); ok && e != nil && e.form != nil {
		f, cmd := e.form.Update(msg)
		e.form = f.(Form)
		return m, cmd
	}
	return m, nil
}

func (m *model) key(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := msg.String()
	if k == "ctrl+c" {
		return m, tea.Quit
	}
	_, e, ok := m.selected()
	if m.focused && ok && e != nil && e.form != nil {
		if k == "esc" {
			// What was typed stays; the surface is kept until answered.
			e.form.Blur()
			m.focused = false
			return m, nil
		}
		f, cmd := e.form.Update(msg)
		e.form = f.(Form)
		return m, cmd
	}
	switch k {
	case "q":
		return m, tea.Quit
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor < len(m.inbox.Questions)-1 {
			m.cursor++
		}
	case "r":
		return m, m.fetch()
	case "enter", "tab", "right", "l":
		if ok && e != nil && e.form != nil {
			m.focused = true
			m.status = ""
			return m, e.form.Focus()
		}
	}
	return m, nil
}

// interact turns a surface interaction into an answer.
func (m *model) interact(it Interaction) tea.Cmd {
	q, e, ok := m.selected()
	if !ok || e == nil || e.form == nil || !m.focused {
		return nil
	}
	if it.Submit && it.ID != e.spec.SubmitField() {
		return nil
	}
	value, answers, err := e.spec.Answer(it.ID, it.Action, e.form.FieldValues())
	if err != nil {
		m.setStatus(true, "%v", err)
		return nil
	}
	if !answers {
		return nil
	}
	m.setStatus(false, "sending…")
	id := q.ID
	return func() tea.Msg {
		_, err := m.c.Answer(m.ctx, id, value)
		return answeredMsg{id, err}
	}
}

// applyInbox takes a fresh inbox, keeping the surfaces (and what was typed
// into them) of questions that are still open.
func (m *model) applyInbox(in Inbox) {
	selectedID := ""
	if q, _, ok := m.selected(); ok {
		selectedID = q.ID
	}
	open := map[string]bool{}
	for _, q := range in.Questions {
		open[q.ID] = true
		if _, ok := m.forms[q.ID]; ok {
			continue
		}
		spec := SpecFor(q, canRender)
		f, err := render(spec.Messages)
		if f != nil {
			f.SetSize(m.formWidth(), m.height)
		}
		m.forms[q.ID] = &entry{spec: spec, form: f, err: err}
	}
	for id := range m.forms {
		if !open[id] {
			delete(m.forms, id)
		}
	}
	m.inbox = in
	m.cursor = max(0, min(m.cursor, len(in.Questions)-1))
	if i := slices.IndexFunc(in.Questions, func(q broker.QuestionView) bool { return q.ID == selectedID }); i >= 0 {
		m.cursor = i
	} else if m.focused {
		// The question being answered was settled elsewhere.
		m.focused = false
	}
}

func (m *model) formWidth() int { return max(20, m.width-4) }

var (
	stTitle  = lipgloss.NewStyle().Bold(true)
	stHead   = lipgloss.NewStyle().Bold(true).Underline(true).MarginTop(1)
	stFaint  = lipgloss.NewStyle().Faint(true)
	stSel    = lipgloss.NewStyle().Reverse(true)
	stErr    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	stOK     = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	stActive = lipgloss.NewStyle().Foreground(lipgloss.Color("4"))
	stWarn   = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	stBox    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1)
)

func (m *model) View() tea.View {
	var sb strings.Builder
	who := m.me.Name
	if who == "" {
		who = m.me.ID
	}
	conn := stOK.Render("● live")
	if m.conn != nil {
		conn = stErr.Render("● reconnecting to " + m.c.BaseURL)
	}
	sb.WriteString(stTitle.Render("phei") + stFaint.Render(" · "+who+" · ") + conn + "\n")

	sb.WriteString(stHead.Render(fmt.Sprintf("Questions (%d)", len(m.inbox.Questions))) + "\n")
	if len(m.inbox.Questions) == 0 {
		sb.WriteString(stFaint.Render("Nothing to answer.") + "\n")
	}
	for i, q := range m.inbox.Questions {
		prompt, _, _ := strings.Cut(q.Prompt, "\n")
		line := fmt.Sprintf("%s · %s · %s", agentName(q.Agent), prompt, ago(q.Created))
		if q.Urgency == "high" {
			line = "! " + line
		}
		line = ansi.Truncate(line, m.width-2, "…")
		if i == m.cursor {
			line = stSel.Render(line)
		}
		sb.WriteString(line + "\n")
	}
	if q, e, ok := m.selected(); ok && e != nil {
		sb.WriteString(m.questionBox(q, e) + "\n")
	}

	sb.WriteString(stHead.Render("Work") + "\n")
	if len(m.inbox.Runs) == 0 {
		sb.WriteString(stFaint.Render("No agent is working for you right now.") + "\n")
	}
	for _, r := range m.inbox.Runs {
		sb.WriteString(ansi.Truncate(runLine(r), m.width, "…") + "\n")
	}

	sb.WriteString("\n")
	if m.status != "" {
		st := stOK
		if m.statusErr {
			st = stErr
		}
		sb.WriteString(st.Render(m.status) + "\n")
	}
	help := "↑/↓ select · enter answer · r refresh · q quit"
	if m.focused {
		help = "tab/shift+tab move · enter press · space toggle · esc back"
	}
	sb.WriteString(stFaint.Render(help))
	v := tea.NewView(sb.String())
	v.AltScreen = true
	v.WindowTitle = fmt.Sprintf("phei (%d)", len(m.inbox.Questions))
	return v
}

func (m *model) questionBox(q broker.QuestionView, e *entry) string {
	var sb strings.Builder
	meta := fmt.Sprintf("%s · asked %s · expires %s", agentName(q.Agent), ago(q.Created), until(q.Expires))
	if len(q.Default) > 0 {
		meta += " · default " + string(q.Default)
	}
	sb.WriteString(stFaint.Render(meta) + "\n")
	if e.spec.Note != "" {
		sb.WriteString(stWarn.Render(e.spec.Note) + "\n")
	}
	switch {
	case e.form != nil:
		sb.WriteString(e.form.View().Content)
	case e.err != nil:
		sb.WriteString(q.Prompt + "\n" + stErr.Render("cannot show this question: "+e.err.Error()))
	}
	box := stBox.Width(m.width)
	if m.focused {
		box = box.BorderForeground(lipgloss.Color("4"))
	} else {
		box = box.BorderForeground(lipgloss.Color("8"))
	}
	return box.Render(sb.String())
}

func runLine(r broker.RunView) string {
	var mark string
	switch r.Status {
	case broker.RunActive:
		mark = stActive.Render("●")
	case broker.RunSuccess:
		mark = stOK.Render("✓")
	case broker.RunCancelled:
		mark = stFaint.Render("○")
	default:
		mark = stErr.Render("✗")
	}
	line := fmt.Sprintf("%s %s %s", mark, stTitle.Render(r.Title), stFaint.Render(agentName(r.Agent)+" · "+ago(r.Updated)))
	if r.Status == broker.RunActive {
		line += " " + bar(r.Percent, 12)
		if r.Step != "" {
			line += " " + r.Step
		}
		if r.Message != "" {
			line += " " + r.Message
		}
	} else if r.Summary != "" {
		line += " " + r.Summary
	}
	return line
}

func bar(percent float64, width int) string {
	n := int(percent / 100 * float64(width))
	n = max(0, min(width, n))
	return stActive.Render(strings.Repeat("█", n)) + stFaint.Render(strings.Repeat("░", width-n)) + fmt.Sprintf(" %3.0f%%", percent)
}

func agentName(a string) string {
	if a == "" {
		return "agent"
	}
	return a
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return t.Format("2 Jan")
}

func until(t time.Time) string {
	d := time.Until(t)
	switch {
	case d <= 0:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("in %d min", int(d.Minutes())+1)
	}
	return fmt.Sprintf("in %d h", int(d.Hours()))
}
