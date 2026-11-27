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
	"fmt"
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

	"gitlab.autonubil.net/czeumer/phei/internal/config"
	"gitlab.autonubil.net/czeumer/phei/pkg/driver"
	"gitlab.autonubil.net/czeumer/phei/pkg/sdk"
)

// BinaryPrefix is the name prefix of a driver plugin binary.
const BinaryPrefix = "phei-driver-"

// AnswerSink takes answers drivers receive on their own connections;
// pluginName is the plugin that received it. The result goes back to the
// driver when the answer carries a token.
type AnswerSink func(ctx context.Context, pluginName string, a driver.Answer) driver.AnswerResult

// Host implements broker.Drivers.
type Host struct {
	cfg  *config.Config
	log  *slog.Logger
	sink AnswerSink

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
	matches, _ := filepath.Glob(filepath.Join(h.cfg.PluginDir, BinaryPrefix+"*"))
	for _, path := range matches {
		h.load(ctx, path)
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
			path := ev.Name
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
	cur := h.current(path)
	if cur != nil && !st.ModTime().After(cur.modTime) {
		return
	}

	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  sdk.HandshakeConfig,
		Plugins:          plugin.PluginSet{sdk.PluginName: &sdk.GRPCPlugin{}},
		Cmd:              exec.Command(path),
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
	conf, err := h.cfg.DriverConfig(name)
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
	h.log.Info("plugin loaded", "plugin", name, "version", info.Version, "channels", names, "reload", cur != nil)
}

// swap makes p the current generation of its plugin for every channel it
// serves, starts its answer stream and stops the previous generation.
func (h *Host) swap(p *loaded, info driver.Info) error {
	infos := info.ChannelInfos()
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
