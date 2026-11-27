package tui

import (
	"fmt"

	tea "charm.land/bubbletea/v2"
	"github.com/joestump-agent/a2tea"
	"github.com/joestump-agent/a2tea/event"
	"github.com/tmc/a2ui"
)

// This file is the only one that knows a2tea, so the renderer can be
// replaced (a fork, an A2UI v1.0 renderer) without touching the rest.

// Form is a rendered surface the TUI embeds.
type Form interface {
	tea.Model
	SetSize(width, height int)
	Focus() tea.Cmd
	Blur()
	// EditingText reports whether keys are being typed into a field, so the
	// TUI does not take them as its own shortcuts.
	EditingText() bool
	FieldValues() map[string]any
}

// render draws messages as a Form.
func render(msgs []a2ui.ServerMessage) (Form, error) {
	m, err := a2tea.Render(msgs)
	if err != nil {
		return nil, err
	}
	f, ok := m.(Form)
	if !ok {
		return nil, fmt.Errorf("a2tea returned a %T, which is not embeddable", m)
	}
	return f, nil
}

// canRender reports whether msgs make a surface the renderer can draw.
func canRender(msgs []a2ui.ServerMessage) bool {
	_, err := a2tea.Render(msgs)
	return err == nil
}

// Interaction is what a Form reports: a button pressed or a field submitted.
type Interaction struct {
	SurfaceID string
	ID        string
	Action    *a2ui.EventAction
	// Submit is true for Enter in a text field rather than a button.
	Submit bool
}

// interaction recognises a Form's event messages.
func interaction(msg tea.Msg) (Interaction, bool) {
	switch e := msg.(type) {
	case event.ButtonClicked:
		return Interaction{SurfaceID: e.SurfaceID, ID: e.ID, Action: e.Action}, true
	case event.InputSubmitted:
		return Interaction{SurfaceID: e.SurfaceID, ID: e.ID, Submit: true}, true
	}
	return Interaction{}, false
}
