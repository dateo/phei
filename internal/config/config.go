// Package config loads phei's YAML configuration.
package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the whole file.
type Config struct {
	// Listen is the address of the HTTP server: MCP (/mcp), the web inbox,
	// its API and the inbound endpoints of the drivers.
	Listen string `yaml:"listen"`
	// PublicURL is how users and channel providers reach Listen; answer
	// links and webhook URLs are built from it.
	PublicURL string `yaml:"public_url"`
	// Secret signs answer links and inbox cookies. Empty generates one per
	// start, so links do not survive a restart.
	Secret string `yaml:"secret"`
	// PluginDir holds phei-driver-<name> binaries; it is watched for changes.
	PluginDir string `yaml:"plugin_dir"`
	// StateFile is the bbolt database runs and questions are kept in across
	// restarts. Empty keeps them in memory only.
	StateFile string         `yaml:"state_file"`
	Defaults  Defaults       `yaml:"defaults"`
	Users     []User         `yaml:"users"`
	Drivers   map[string]any `yaml:"drivers"`
}

// Defaults for questions whose agent did not say.
type Defaults struct {
	AskTimeout       time.Duration `yaml:"ask_timeout"`
	ProgressInterval time.Duration `yaml:"progress_interval"`
	// Retention is how long answered questions and ended runs are kept.
	Retention time.Duration `yaml:"retention"`
	// RunGrace is how long after a restart an active run waits for its
	// agent to report again before it is abandoned.
	RunGrace time.Duration `yaml:"run_grace"`
}

// User is a person phei brokers for. Each MCP session belongs to one user,
// established by the bearer token the agent connects with.
type User struct {
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
	// TokenSHA256 are hex SHA-256 hashes of the user's bearer tokens
	// (`phei token` makes one).
	TokenSHA256 []string `yaml:"token_sha256"`
	// Addresses are the user's identities per driver: a Slack user id, a
	// mail address, a phone number. Answers are only accepted from these.
	Addresses map[string]string `yaml:"addresses"`
	Routes    []Route           `yaml:"routes"`
}

// Route sends some events of a user to one driver. With After, a route only
// gets questions still unanswered by then (escalation).
type Route struct {
	Driver string        `yaml:"driver"`
	After  time.Duration `yaml:"after"`
	// Events limits the route to start, progress, end, end:<status>, ask.
	// Empty means all but progress: progress is edited into messages a
	// channel can edit, and only posted anew where a route lists it.
	Events []string `yaml:"events"`
	// MinUrgency skips anything below low, normal, high.
	MinUrgency string `yaml:"min_urgency"`
}

// Load reads and checks a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// Paths in the file are relative to it, not to wherever phei was
	// started from (an agent starts a stdio phei anywhere).
	dir := filepath.Dir(path)
	for _, p := range []*string{&c.StateFile, &c.PluginDir} {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
	return &c, c.normalize()
}

func (c *Config) normalize() error {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:7777"
	}
	if c.PublicURL == "" {
		c.PublicURL = "http://" + c.Listen
	}
	c.PublicURL = strings.TrimSuffix(c.PublicURL, "/")
	if c.Defaults.AskTimeout == 0 {
		c.Defaults.AskTimeout = 24 * time.Hour
	}
	if c.Defaults.ProgressInterval == 0 {
		c.Defaults.ProgressInterval = 2 * time.Second
	}
	if c.Defaults.Retention == 0 {
		c.Defaults.Retention = 7 * 24 * time.Hour
	}
	if c.Defaults.RunGrace == 0 {
		c.Defaults.RunGrace = 10 * time.Minute
	}
	seen := map[string]bool{}
	for i, u := range c.Users {
		if u.ID == "" {
			return fmt.Errorf("users[%d]: id is required", i)
		}
		if seen[u.ID] {
			return fmt.Errorf("users[%d]: duplicate id %q", i, u.ID)
		}
		seen[u.ID] = true
		if len(u.Routes) == 0 {
			c.Users[i].Routes = []Route{{Driver: "inbox"}}
		}
	}
	return nil
}

// User returns the user with id, or nil.
func (c *Config) User(id string) *User {
	for i := range c.Users {
		if c.Users[i].ID == id {
			return &c.Users[i]
		}
	}
	return nil
}

// UserByToken returns the user a bearer token belongs to, or nil.
func (c *Config) UserByToken(token string) *User {
	sum := sha256.Sum256([]byte(token))
	want := hex.EncodeToString(sum[:])
	for i := range c.Users {
		for _, h := range c.Users[i].TokenSHA256 {
			if subtle.ConstantTimeCompare([]byte(strings.ToLower(h)), []byte(want)) == 1 {
				return &c.Users[i]
			}
		}
	}
	return nil
}

// UserByAddress returns the user whose address on driver is identity, or nil.
func (c *Config) UserByAddress(driver, identity string) *User {
	for i := range c.Users {
		if a, ok := c.Users[i].Addresses[driver]; ok && strings.EqualFold(a, identity) {
			return &c.Users[i]
		}
	}
	return nil
}

// DriverConfig is a driver's section as JSON, the form a plugin receives.
func (c *Config) DriverConfig(name string) (json.RawMessage, error) {
	sec, ok := c.Drivers[name]
	if !ok {
		return json.RawMessage("{}"), nil
	}
	return json.Marshal(sec)
}
