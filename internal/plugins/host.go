// Package plugins runs channel drivers: the built-in ones and
// phei-driver-<name> binaries from the plugin directory, as hashicorp
// go-plugin gRPC subprocesses. The directory is watched; a new or changed
// binary is started, configured and swapped in, and the old generation is
// stopped. Deliveries survive a reload because the broker keeps their refs.
package plugins

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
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

// AnswerSink takes answers drivers receive on their own connections.
type AnswerSink func(ctx context.Context, driverName string, a driver.Answer)

// Host implements broker.Drivers.
type Host struct {
	cfg  *config.Config
	log  *slog.Logger
	sink AnswerSink

	mu      sync.RWMutex
	entries map[string]*entry
}

type entry struct {
	drv        driver.Driver
	info       driver.Info
	generation uint64
	path       string
	modTime    time.Time
	client     *plugin.Client     // nil for built-ins
	stop       context.CancelFunc // ends the answer stream
	restarting atomic.Bool
}

// New returns a host. Register built-ins, then Start it.
func New(cfg *config.Config, log *slog.Logger, sink AnswerSink) *Host {
	return &Host{cfg: cfg, log: log, sink: sink, entries: map[string]*entry{}}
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
	h.swap(info.Name, &entry{drv: d, info: info})
	return nil
}

// Get implements broker.Drivers.
func (h *Host) Get(name string) (driver.Driver, driver.Info, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	e, ok := h.entries[name]
	if !ok {
		return nil, driver.Info{}, false
	}
	if e.client != nil && e.client.Exited() {
		// The plugin died: start the next generation, and let this
		// delivery fail rather than wait for it.
		if e.restarting.CompareAndSwap(false, true) {
			h.log.Warn("plugin exited, restarting", "driver", name)
			go h.restart(e.path)
		}
		return nil, driver.Info{}, false
	}
	return e.drv, e.info, true
}

func (h *Host) restart(path string) {
	h.mu.Lock()
	if e, ok := h.entries[nameOf(path)]; ok {
		e.modTime = time.Time{}
	}
	h.mu.Unlock()
	h.load(context.Background(), path)
}

// Infos lists the loaded drivers.
func (h *Host) Infos() []driver.Info {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []driver.Info
	for _, e := range h.entries {
		out = append(out, e.info)
	}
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
					h.unload(nameOf(path), path)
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

// load starts the binary at path and swaps it in, unless the running
// generation is the same file.
func (h *Host) load(ctx context.Context, path string) {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		return
	}
	name := nameOf(path)
	h.mu.RLock()
	cur := h.entries[name]
	h.mu.RUnlock()
	if cur != nil && cur.path == path && !st.ModTime().After(cur.modTime) {
		return
	}

	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  sdk.HandshakeConfig,
		Plugins:          plugin.PluginSet{sdk.PluginName: &sdk.GRPCPlugin{}},
		Cmd:              exec.Command(path),
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Logger:           hclog.New(&hclog.LoggerOptions{Name: "plugin." + name, Level: hclog.Info}),
	})
	fail := func(err error) {
		client.Kill()
		h.log.Error("plugin not loaded", "driver", name, "path", path, "err", err)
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
		fail(fmt.Errorf("binary is named %q but the driver calls itself %q", name, info.Name))
		return
	}
	conf, err := h.cfg.DriverConfig(name)
	if err == nil {
		err = drv.Configure(ctx, conf)
	}
	if err != nil {
		fail(fmt.Errorf("configure: %w", err))
		return
	}
	h.swap(name, &entry{drv: drv, info: info, path: path, modTime: st.ModTime(), client: client})
	h.log.Info("plugin loaded", "driver", name, "version", info.Version, "reload", cur != nil)
}

// swap makes e the current generation of name, starts its answer stream and
// stops the previous generation.
func (h *Host) swap(name string, e *entry) {
	actx, stop := context.WithCancel(context.Background())
	e.stop = stop
	h.mu.Lock()
	old := h.entries[name]
	if old != nil {
		e.generation = old.generation + 1
	}
	h.entries[name] = e
	h.mu.Unlock()

	if ch, err := e.drv.Answers(actx); err != nil {
		h.log.Warn("answer stream", "driver", name, "err", err)
	} else if ch != nil {
		go func() {
			for a := range ch {
				h.sink(actx, name, a)
			}
		}()
	}
	if old != nil {
		old.stop()
		if old.client != nil {
			old.client.Kill()
		}
	}
}

func (h *Host) unload(name, path string) {
	h.mu.Lock()
	e, ok := h.entries[name]
	if !ok || e.path != path {
		h.mu.Unlock()
		return
	}
	delete(h.entries, name)
	h.mu.Unlock()
	e.stop()
	if e.client != nil {
		e.client.Kill()
	}
	h.log.Info("plugin unloaded", "driver", name)
}

// Close stops every plugin.
func (h *Host) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, e := range h.entries {
		e.stop()
		if e.client != nil {
			e.client.Kill()
		}
		delete(h.entries, name)
	}
}
