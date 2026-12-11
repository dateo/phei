// Package config loads phei's YAML configuration.
package config

import (
	"cmp"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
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
	// publicDefault: PublicURL came from Listen, not from the file.
	publicDefault bool
	// PublicURL is how users and channel providers reach Listen; answer
	// links and webhook URLs are built from it.
	PublicURL string `yaml:"public_url"`
	// Secret signs answer links and inbox cookies. Empty generates one per
	// start, so links do not survive a restart.
	Secret string `yaml:"secret"`
	// SecretEnv names an environment variable holding the secret instead,
	// so the file need not hold it. Not together with secret.
	SecretEnv string `yaml:"secret_env"`
	// PluginDir holds phei-driver-<name> binaries; it is watched for changes.
	PluginDir string `yaml:"plugin_dir"`
	// PluginKeys are the minisign public keys plugins must be signed with,
	// in a <binary>.minisig next to each: a key itself (the RW… line) or
	// the path to a .pub file. Without any, plugins load unsigned.
	PluginKeys []string `yaml:"plugin_keys"`
	// PluginExecDir is where phei puts the checked copy of a plugin it
	// starts; empty means a private temporary directory.
	PluginExecDir string `yaml:"plugin_exec_dir"`
	// StateFile is the bbolt database runs and questions are kept in across
	// restarts. Empty keeps them in memory only.
	StateFile string   `yaml:"state_file"`
	Defaults  Defaults `yaml:"defaults"`
	// OIDC, if set, lets users log in to the web inbox with an identity
	// provider.
	OIDC    *OIDC          `yaml:"oidc"`
	Users   []User         `yaml:"users"`
	Drivers map[string]any `yaml:"drivers"`
	// Spawner, if set, starts interactive sessions for team leaders
	// (team_spawn); without it phei cannot start sessions.
	Spawner *Spawner `yaml:"spawner"`
}

// Spawner is the service that starts a session on an agent: phei POSTs
// {agent, team, task, prompt, root} to URL with the token as bearer.
type Spawner struct {
	URL      string `yaml:"url"`
	TokenEnv string `yaml:"token_env"`
	Token    string `yaml:"-"`
}

// OIDC is an OpenID Connect provider for the web inbox. Its redirect URI
// is <public_url>/auth/callback.
type OIDC struct {
	Issuer          string   `yaml:"issuer"`
	ClientID        string   `yaml:"client_id"`
	ClientSecret    string   `yaml:"client_secret"`
	ClientSecretEnv string   `yaml:"client_secret_env"`
	Scopes          []string `yaml:"scopes"`
	// Claim is the ID token claim that identifies the user, matched
	// against users[].oidc (default: email).
	Claim string `yaml:"claim"`
	// RequireVerifiedEmail, with claim email, takes a login only when the
	// ID token says email_verified: true. Without it, a token that lacks
	// the claim counts as verified (Entra ID never sends it); one with
	// email_verified: false never does. Set it for providers that send the
	// claim (Google, Keycloak).
	RequireVerifiedEmail bool `yaml:"require_verified_email"`
	// Name labels the login button.
	Name string `yaml:"name"`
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
	// (`phei token` makes one). Users can also make their own in the web
	// inbox.
	TokenSHA256 []string `yaml:"token_sha256"`
	// AdminSHA256 are hashes of the tokens that act as the user, not as one
	// of their agents, e.g. the token of a UI that acts for the user. Once
	// set, only these (and a login with one of them, or OIDC) may read the
	// inbox, answer questions, send messages to sessions, manage tokens and
	// change teams; the tokens in token_sha256 (agents') may only read teams.
	// Without it, every token of the user counts as the user.
	AdminSHA256 []string `yaml:"admin_sha256"`
	// OIDC is the user's value of oidc.claim (e.g. their mail address);
	// empty means their id.
	OIDC string `yaml:"oidc"`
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
	// TeamRuns false leaves out the runs of sessions in a team (their turns
	// are the team's business, a phone needn't show them). Default true.
	TeamRuns *bool `yaml:"team_runs"`
}

// LeavesOutTeamRuns tells a route with team_runs: false.
func (r Route) LeavesOutTeamRuns() bool { return r.TeamRuns != nil && !*r.TeamRuns }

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
	paths := []*string{&c.StateFile, &c.PluginDir, &c.PluginExecDir}
	for i, k := range c.PluginKeys {
		// A minisign key in base64 starts with "RW"; else it is a file.
		if !strings.HasPrefix(k, "RW") && !strings.Contains(k, "\n") {
			paths = append(paths, &c.PluginKeys[i])
		}
	}
	for _, p := range paths {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
	return &c, c.normalize()
}

// DefaultListen is where phei listens unless told otherwise: on every
// interface, so agents in containers and on other machines reach it.
const DefaultListen = ":7777"

// SetListen changes the listen address, and the public URL with it unless
// the config named one.
func (c *Config) SetListen(addr string) {
	c.Listen = addr
	if c.publicDefault {
		c.PublicURL = "http://" + publicAddr(addr)
	}
}

// publicAddr is how others reach listen: on every interface (no host,
// 0.0.0.0, ::), that is this machine's name.
func publicAddr(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if host == "" || net.ParseIP(host).IsUnspecified() {
		host, err = os.Hostname()
		if err != nil || host == "" {
			host = "localhost"
		}
	}
	return net.JoinHostPort(host, port)
}

// LoopbackOnly says whether listen is reachable only from this machine.
func LoopbackOnly(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *Config) normalize() error {
	if c.SecretEnv != "" {
		if c.Secret != "" {
			return fmt.Errorf("secret and secret_env: set only one")
		}
		if c.Secret = os.Getenv(c.SecretEnv); c.Secret == "" {
			return fmt.Errorf("secret_env: $%s is empty or not set", c.SecretEnv)
		}
	}
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	c.publicDefault = c.PublicURL == ""
	if c.publicDefault {
		c.PublicURL = "http://" + publicAddr(c.Listen)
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
	if o := c.OIDC; o != nil {
		if o.ClientSecretEnv != "" {
			o.ClientSecret = os.Getenv(o.ClientSecretEnv)
		}
		if o.Issuer == "" || o.ClientID == "" {
			return fmt.Errorf("oidc: issuer and client_id are required")
		}
		if len(o.Scopes) == 0 {
			o.Scopes = []string{"openid", "profile", "email"}
		}
		if o.Claim == "" {
			o.Claim = "email"
		}
		if o.RequireVerifiedEmail && o.Claim != "email" {
			return fmt.Errorf("oidc: require_verified_email needs claim: email")
		}
		if o.Name == "" {
			o.Name = "single sign-on"
		}
	}
	if sp := c.Spawner; sp != nil {
		if sp.URL == "" {
			return fmt.Errorf("spawner: url is required")
		}
		if sp.TokenEnv != "" {
			sp.Token = os.Getenv(sp.TokenEnv)
		}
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
	u, _ := c.tokenUser(token)
	return u
}

// IsAdminToken tells whether token may act as the user on their teams: one
// of their admin tokens, or any of their tokens when they have none
// configured (as before admin tokens existed).
func (c *Config) IsAdminToken(token string) bool {
	u, admin := c.tokenUser(token)
	return admin || (u != nil && len(u.AdminSHA256) == 0)
}

func (c *Config) tokenUser(token string) (*User, bool) {
	sum := sha256.Sum256([]byte(token))
	want := hex.EncodeToString(sum[:])
	match := func(hashes []string) bool {
		for _, h := range hashes {
			if subtle.ConstantTimeCompare([]byte(strings.ToLower(h)), []byte(want)) == 1 {
				return true
			}
		}
		return false
	}
	for i := range c.Users {
		if match(c.Users[i].AdminSHA256) {
			return &c.Users[i], true
		}
		if match(c.Users[i].TokenSHA256) {
			return &c.Users[i], false
		}
	}
	return nil, false
}

// UserByOIDC returns the user whose oidc value (or id) is v, or nil.
func (c *Config) UserByOIDC(v string) *User {
	for i := range c.Users {
		u := &c.Users[i]
		if strings.EqualFold(cmp.Or(u.OIDC, u.ID), v) {
			return u
		}
	}
	return nil
}

// UserByAddress returns the user whose address on driver is identity, or nil.
func (c *Config) UserByAddress(driver, identity string) *User {
	for i := range c.Users {
		if a, ok := c.Users[i].Addresses[driver]; ok && SameAddress(a, identity) {
			return &c.Users[i]
		}
	}
	return nil
}

// SameAddress compares addresses ignoring case; phone numbers compare by
// their digits, so "+49 151 2345678" is "491512345678" as WhatsApp has it.
func SameAddress(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	da, ok := phoneDigits(a)
	if !ok {
		return false
	}
	db, ok := phoneDigits(b)
	return ok && da == db
}

// phoneDigits is the digits of an international phone number written with
// an optional leading + and spaces, dashes, dots or parentheses.
func phoneDigits(s string) (string, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "+")
	var d strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			d.WriteRune(r)
		case r == ' ' || r == '-' || r == '.' || r == '(' || r == ')':
		default:
			return "", false
		}
	}
	return d.String(), d.Len() >= 7
}

// DriverConfig is a driver's section as JSON, the form a plugin receives.
func (c *Config) DriverConfig(name string) (json.RawMessage, error) {
	sec, ok := c.Drivers[name]
	if !ok {
		return json.RawMessage("{}"), nil
	}
	return json.Marshal(sec)
}
