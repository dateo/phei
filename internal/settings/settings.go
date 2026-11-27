// Package settings keeps what each user chooses for themselves, such as how
// their agents' questions reach them.
package settings

import (
	"errors"
	"fmt"
	"sync"
)

// Question modes: how an agent with its own way to ask the human (a prompt
// in its UI) and phei's ask_user work together.
const (
	// ModeMirror asks in both and takes whichever answer comes first.
	ModeMirror = "mirror"
	// ModePhei asks only through phei, for work nobody watches locally.
	ModePhei = "phei"
	// ModeLocal asks only in the client; phei only gets reports.
	ModeLocal = "local"
)

// Modes lists the question modes, the default first.
var Modes = []string{ModeMirror, ModePhei, ModeLocal}

// Settings are one user's.
type Settings struct {
	QuestionMode string `json:"question_mode"`
}

// Default is what a user who chose nothing has.
func Default() Settings { return Settings{QuestionMode: ModeMirror} }

// Store keeps settings across restarts.
type Store interface {
	PutSettings(user string, s Settings) error
	LoadSettings() (map[string]Settings, error)
}

// ErrInvalid is a setting that does not exist.
var ErrInvalid = errors.New("invalid setting")

// Manager holds every user's settings.
type Manager struct {
	store Store // nil: in memory only

	mu    sync.RWMutex
	users map[string]Settings
}

// New loads the settings of store; a nil store keeps them in memory.
func New(store Store) (*Manager, error) {
	m := &Manager{store: store, users: map[string]Settings{}}
	if store == nil {
		return m, nil
	}
	all, err := store.LoadSettings()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	for u, s := range all {
		m.users[u] = normalize(s)
	}
	return m, nil
}

func normalize(s Settings) Settings {
	if s.QuestionMode == "" {
		s.QuestionMode = Default().QuestionMode
	}
	return s
}

// Get returns user's settings, defaults filled in. A nil Manager has only
// defaults.
func (m *Manager) Get(user string) Settings {
	if m == nil {
		return Default()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s, ok := m.users[user]; ok {
		return s
	}
	return Default()
}

// SetQuestionMode sets user's question mode.
func (m *Manager) SetQuestionMode(user, mode string) (Settings, error) {
	valid := false
	for _, v := range Modes {
		valid = valid || v == mode
	}
	if !valid {
		return Settings{}, fmt.Errorf("%w: question_mode must be one of mirror, phei, local", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.users[user]
	s.QuestionMode = mode
	s = normalize(s)
	if m.store != nil {
		if err := m.store.PutSettings(user, s); err != nil {
			return Settings{}, err
		}
	}
	m.users[user] = s
	return s, nil
}
