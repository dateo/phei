// Package plugins runs channel drivers: the built-in ones and
// phei-driver-<name> binaries from the plugin directory, as hashicorp
// go-plugin gRPC subprocesses. The directory is watched; a new or changed
// binary is started, configured and swapped in, and the old generation is
// stopped. Deliveries survive a reload because the broker keeps their refs.
//
// A plugin may serve several channels (one bot for Teams and Outlook); each
// is a driver name of its own that routes refer to, with its own
// capabilities, and all of them reload with the plugin.
package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"

	"github.com/dateo/phei/internal/config"
	"github.com/dateo/phei/pkg/driver"
	"github.com/dateo/phei/pkg/sdk"
)

// BinaryPrefix is the name prefix of a driver plugin binary.
const BinaryPrefix = "phei-driver-"

// SignatureSuffix ends the name of a plugin's minisign signature, next to
// the binary.
const SignatureSuffix = ".minisig"

// checked reads the binary at path, checks its signature against the
// plugin keys, and writes the very bytes it checked to a file of its own
// in the exec directory, so that replacing the binary after the check
// changes nothing. It returns that file, its SHA-256 and who signed it.
func (h *Host) checked(path string) (exe string, sum []byte, signer string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", nil, "", err
	}
	signer = "unsigned"
	if len(h.keys) > 0 {
		sig, err := os.ReadFile(path + SignatureSuffix)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, "", fmt.Errorf("not signed: %s is missing", filepath.Base(path)+SignatureSuffix)
		}
		if err != nil {
			return "", nil, "", err
		}
		key, comment, err := verifySignature(h.keys, data, sig)
		if err != nil {
			return "", nil, "", fmt.Errorf("signature: %w", err)
		}
		signer = key.String()
		if comment != "" {
			signer += " (" + comment + ")"
		}
	}
	f, err := os.CreateTemp(h.execDir, filepath.Base(path)+".*")
	if err != nil {
		return "", nil, "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o700)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", nil, "", err
	}
	s := sha256.Sum256(data)
	return f.Name(), s[:], signer, nil
}

// AnswerSink takes answers drivers receive on their own connections;
// pluginName is the plugin that received it. The result goes back to the
// driver when the answer carries a token.
type AnswerSink func(ctx context.Context, pluginName string, a driver.Answer) driver.AnswerResult

// Host implements broker.Drivers.
type Host struct {
	cfg  *config.Config
	log  *slog.Logger
	sink AnswerSink

	// keys are the plugin_keys plugins must be signed with; none means
	// plugins load unsigned. execDir holds the checked copies phei starts.
	keys       []PublicKey
	execDir    string
	ownExecDir bool

	mu sync.RWMutex
	// channels maps every driver name routes can use to its plugin.
	channels map[string]*channel
}

// channel is one driver name and the plugin behind it.
type channel struct {
	info driver.Info
	p    *loaded
}

// loaded is one running generation of a plugin (or a built-in).
type loaded struct {
	name       string
	drv        driver.Driver
	generation uint64
	path       string
	modTime    time.Time
	client     *plugin.Client     // nil for built-ins
	stop       context.CancelFunc // ends the answer stream
	restarting atomic.Bool
}

// New returns a host. Register built-ins, then Start it.
func New(cfg *config.Config, log *slog.Logger, sink AnswerSink) *Host {
	return &Host{cfg: cfg, log: log, sink: sink, channels: map[string]*channel{}}
}

// Register adds a built-in driver.
func (h *Host) Register(ctx context.Context, d driver.Driver) error {
	info, err := d.Describe(ctx)
	if err != nil {
		return err
	}
	conf, err := h.cfg.DriverConfig(info.Name)
	if err != nil {
		return err
	}
	if err := d.Configure(ctx, conf); err != nil {
		return fmt.Errorf("configure %s: %w", info.Name, err)
	}
	if info, err = describeConfigured(ctx, d, info.Name); err != nil {
		return err
	}
	return h.swap(&loaded{name: info.Name, drv: d}, info)
}

// Get implements broker.Drivers: the driver behind a channel name and that
// channel's info.
func (h *Host) Get(name string) (driver.Driver, driver.Info, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.channels[name]
	if !ok {
		return nil, driver.Info{}, false
	}
	if p := c.p; p.client != nil && p.client.Exited() {
		// The plugin died: start the next generation, and let this
		// delivery fail rather than wait for it.
		if p.restarting.CompareAndSwap(false, true) {
			h.log.Warn("plugin exited, restarting", "plugin", p.name)
			go h.restart(p.path)
		}
		return nil, driver.Info{}, false
	}
	return c.p.drv, c.info, true
}

func (h *Host) restart(path string) {
	h.mu.Lock()
	for _, c := range h.channels {
		if c.p.path == path {
			c.p.modTime = time.Time{}
		}
	}
	h.mu.Unlock()
	h.load(context.Background(), path)
}

// Infos lists the channels, sorted by name.
func (h *Host) Infos() []driver.Info {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []driver.Info
	for _, c := range h.channels {
		out = append(out, c.info)
	}
	slices.SortFunc(out, func(a, b driver.Info) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Start loads the plugin directory and watches it until ctx ends.
func (h *Host) Start(ctx context.Context) error {
	if h.cfg.PluginDir == "" {
		return nil
	}
	if err := os.MkdirAll(h.cfg.PluginDir, 0o755); err != nil {
		return err
	}
	keys, err := LoadKeys(h.cfg.PluginKeys)
	if err != nil {
		return err
	}
	h.keys = keys
	if len(keys) == 0 {
		h.log.Warn("plugin_keys is not set: plugins are started without checking a signature")
	}
	if h.execDir = h.cfg.PluginExecDir; h.execDir == "" {
		if h.execDir, err = os.MkdirTemp("", "phei-plugins-"); err != nil {
			return err
		}
		h.ownExecDir = true
	} else if err := os.MkdirAll(h.execDir, 0o700); err != nil {
		return err
	}
	matches, _ := filepath.Glob(filepath.Join(h.cfg.PluginDir, BinaryPrefix+"*"))
	for _, path := range matches {
		if !strings.HasSuffix(path, SignatureSuffix) {
			h.load(ctx, path)
		}
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	if err := w.Add(h.cfg.PluginDir); err != nil {
		w.Close()
		return err
	}
	go h.watch(ctx, w)
	return nil
}

func (h *Host) watch(ctx context.Context, w *fsnotify.Watcher) {
	defer w.Close()
	// A binary is written in many chunks; act once it has been quiet.
	pending := map[string]*time.Timer{}
	for {
		select {
		case <-ctx.Done():
			for _, t := range pending {
				t.Stop()
			}
			return
		case err := <-w.Errors:
			h.log.Warn("plugin watcher", "err", err)
		case ev := <-w.Events:
			if !strings.HasPrefix(filepath.Base(ev.Name), BinaryPrefix) {
				continue
			}
			// A new signature is a reason to try its binary again.
			path := strings.TrimSuffix(ev.Name, SignatureSuffix)
			if t, ok := pending[path]; ok {
				t.Stop()
			}
			pending[path] = time.AfterFunc(500*time.Millisecond, func() {
				if _, err := os.Stat(path); err != nil {
					h.unload(path)
					return
				}
				h.load(ctx, path)
			})
		}
	}
}

func nameOf(path string) string {
	name := strings.TrimPrefix(filepath.Base(path), BinaryPrefix)
	return strings.TrimSuffix(name, filepath.Ext(name))
}

// current returns the running generation of the plugin at path, if any.
func (h *Host) current(path string) *loaded {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, c := range h.channels {
		if c.p.path == path {
			return c.p
		}
	}
	return nil
}

// load starts the binary at path and swaps it in, unless the running
// generation is the same file.
func (h *Host) load(ctx context.Context, path string) {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		return
	}
	name := nameOf(path)
	if _, ok := h.cfg.Drivers[name]; !ok {
		// Only plugins the config asks for run; a plugin directory (or an
		// image) may hold more. `drivers: {name: {}}` runs one on its defaults.
		h.log.Info("plugin not started: the config has no section for it", "plugin", name, "path", path,
			"enable", "drivers: {"+name+": {...}}")
		return
	}
	cur := h.current(path)
	if cur != nil && !st.ModTime().After(cur.modTime) {
		return
	}
	exe, sum, signer, err := h.checked(path)
	if err != nil {
		h.log.Error("plugin not loaded", "plugin", name, "path", path, "err", err)
		return
	}
	// The process runs from the copy; it can go once started.
	defer os.Remove(exe)

	conf, confErr := h.cfg.DriverConfig(name)
	cmd := exec.Command(exe)
	cmd.Env = pluginEnv(conf)
	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig: sdk.HandshakeConfig,
		Plugins:         plugin.PluginSet{sdk.PluginName: &sdk.GRPCPlugin{}},
		Cmd:             cmd,
		// The plugin gets only the environment its config names, not
		// phei's secrets for other drivers (see pluginEnv).
		SkipHostEnv:      true,
		SecureConfig:     &plugin.SecureConfig{Checksum: sum, Hash: sha256.New()},
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Logger:           hclog.New(&hclog.LoggerOptions{Name: "plugin." + name, Level: hclog.Info}),
		// What the plugin writes to its stdout and stderr comes over gRPC.
		SyncStdout: &pluginOutput{log: h.log, plugin: name},
		SyncStderr: &pluginOutput{log: h.log, plugin: name},
	})
	fail := func(err error) {
		client.Kill()
		h.log.Error("plugin not loaded", "plugin", name, "path", path, "err", err)
	}
	rpc, err := client.Client()
	if err != nil {
		fail(err)
		return
	}
	raw, err := rpc.Dispense(sdk.PluginName)
	if err != nil {
		fail(err)
		return
	}
	drv := raw.(driver.Driver)
	info, err := drv.Describe(ctx)
	if err != nil {
		fail(err)
		return
	}
	if info.Name != name {
		fail(fmt.Errorf("binary is named %q but the plugin calls itself %q", name, info.Name))
		return
	}
	err = confErr
	if err == nil {
		err = drv.Configure(ctx, conf)
	}
	if err == nil {
		info, err = describeConfigured(ctx, drv, name)
	}
	if err != nil {
		fail(fmt.Errorf("configure: %w", err))
		return
	}
	p := &loaded{name: name, drv: drv, path: path, modTime: st.ModTime(), client: client}
	if err := h.swap(p, info); err != nil {
		fail(err)
		return
	}
	var names []string
	for _, c := range info.ChannelInfos() {
		names = append(names, c.Name)
	}
	h.log.Info("plugin loaded", "plugin", name, "version", info.Version, "channels", names, "reload", cur != nil, "signed", signer)
}

// swap makes p the current generation of its plugin for every channel it
// serves, starts its answer stream and stops the previous generation.
func (h *Host) swap(p *loaded, info driver.Info) error {
	infos := info.ChannelInfos()
	g := &guarded{Driver: p.drv, log: h.log, plugin: p.name, own: map[string]bool{p.name: true}}
	for _, ci := range infos {
		g.own[ci.Name] = true
	}
	p.drv = g
	h.mu.Lock()
	var old *loaded
	for _, c := range h.channels {
		if c.p.name == p.name {
			old = c.p
			break
		}
	}
	for _, ci := range infos {
		if c, ok := h.channels[ci.Name]; ok && c.p.name != p.name {
			h.mu.Unlock()
			return fmt.Errorf("channel %q is already served by %q", ci.Name, c.p.name)
		}
	}
	if old != nil {
		p.generation = old.generation + 1
		for name, c := range h.channels {
			if c.p == old {
				delete(h.channels, name)
			}
		}
	}
	for _, ci := range infos {
		h.channels[ci.Name] = &channel{info: ci, p: p}
	}
	actx, stop := context.WithCancel(context.Background())
	p.stop = stop
	h.mu.Unlock()

	if ch, err := p.drv.Answers(actx); err != nil {
		h.log.Warn("answer stream", "plugin", p.name, "err", err)
	} else if ch != nil {
		go func() {
			for a := range ch {
				if !g.mine(a) {
					if a.Token != "" {
						_, _ = p.drv.CompleteInbound(actx, a.Token, []driver.AnswerResult{{QuestionID: a.QuestionID, Error: errForeign}})
					}
					continue
				}
				res := h.sink(actx, p.name, a)
				if !res.Accepted {
					h.log.Info("answer refused", "plugin", p.name, "question", a.QuestionID, "err", res.Error)
				}
				if a.Token != "" {
					if _, err := p.drv.CompleteInbound(actx, a.Token, []driver.AnswerResult{res}); err != nil {
						h.log.Warn("answer result not delivered", "plugin", p.name, "err", err)
					}
				}
			}
		}()
	}
	if old != nil {
		old.stop()
		if old.client != nil {
			old.client.Kill()
		}
	}
	return nil
}

func (h *Host) unload(path string) {
	h.mu.Lock()
	var p *loaded
	for name, c := range h.channels {
		if c.p.path == path {
			p = c.p
			delete(h.channels, name)
		}
	}
	h.mu.Unlock()
	if p == nil {
		return
	}
	p.stop()
	if p.client != nil {
		p.client.Kill()
	}
	h.log.Info("plugin unloaded", "plugin", p.name)
}

// Close stops every plugin.
func (h *Host) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ownExecDir {
		defer os.RemoveAll(h.execDir)
	}
	stopped := map[*loaded]bool{}
	for name, c := range h.channels {
		if !stopped[c.p] {
			stopped[c.p] = true
			c.p.stop()
			if c.p.client != nil {
				c.p.client.Kill()
			}
		}
		delete(h.channels, name)
	}
}

// pluginOutput logs what a plugin writes, a line at a time.
type pluginOutput struct {
	log    *slog.Logger
	plugin string

	mu  sync.Mutex
	buf []byte
}

func (w *pluginOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimSpace(string(w.buf[:i])); line != "" {
			w.log.Info("plugin output", "plugin", w.plugin, "line", line)
		}
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 64<<10 {
		w.log.Info("plugin output", "plugin", w.plugin, "line", string(w.buf))
		w.buf = nil
	}
	return len(p), nil
}

const errForeign = "forbidden: the answer names a channel of another driver"

// guarded is a driver as phei sees it: answers it reports may only name its
// own channels (or its plugin name) as their channel and identity key, so a
// plugin cannot speak for users on another driver's channel.
type guarded struct {
	driver.Driver
	log    *slog.Logger
	plugin string
	own    map[string]bool
}

// mine reports whether a stays within the driver's own channels, and logs
// it when not.
func (g *guarded) mine(a driver.Answer) bool {
	if (a.Channel == "" || g.own[a.Channel]) && (a.IdentityKey == "" || g.own[a.IdentityKey]) {
		return true
	}
	g.log.Warn("answer dropped: it names a channel the plugin does not serve", "plugin", g.plugin,
		"channel", a.Channel, "identity_key", a.IdentityKey, "question", a.QuestionID)
	return false
}

// HandleInbound drops the answers that name a channel the driver does not
// serve.
func (g *guarded) HandleInbound(ctx context.Context, req driver.InboundRequest) (driver.InboundResponse, error) {
	resp, err := g.Driver.HandleInbound(ctx, req)
	if err != nil || len(resp.Answers) == 0 {
		return resp, err
	}
	kept := resp.Answers[:0:0]
	for _, a := range resp.Answers {
		if g.mine(a) {
			kept = append(kept, a)
		}
	}
	resp.Answers = kept
	return resp, nil
}

// baseEnv are the environment variables every plugin gets, if set: what a
// program needs to run, find certificates and reach the network.
var baseEnv = []string{
	"PATH", "HOME", "TMPDIR", "TZ", "LANG", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
}

// pluginEnv is the environment a plugin with config conf runs with:
// baseEnv and the variables its config names in "*_env" keys, at any depth
// (bot_token_env, smtp.password_env, ...).
func pluginEnv(conf json.RawMessage) []string {
	names := slices.Clone(baseEnv)
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				if s, ok := x.(string); ok && strings.HasSuffix(k, "_env") && s != "" {
					names = append(names, s)
				} else {
					walk(x)
				}
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	var v any
	if json.Unmarshal(conf, &v) == nil {
		walk(v)
	}
	var env []string
	for _, n := range names {
		if val, ok := os.LookupEnv(n); ok && !slices.Contains(env, n+"="+val) {
			env = append(env, n+"="+val)
		}
	}
	return env
}

// describeConfigured asks a configured driver again: what it can do may
// depend on its config (Matrix is secure only with encryption on).
func describeConfigured(ctx context.Context, d driver.Driver, name string) (driver.Info, error) {
	info, err := d.Describe(ctx)
	if err != nil {
		return driver.Info{}, err
	}
	if info.Name != name {
		return driver.Info{}, fmt.Errorf("the plugin calls itself %q after configuring, not %q", info.Name, name)
	}
	return info, nil
}
