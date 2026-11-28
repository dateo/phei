package plugins

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/blake2b"

	"gitlab.autonubil.net/czeumer/phei/internal/config"
)

// Made with aead.dev/minisign, an implementation of its own: a legacy
// signature over the data ("Ed") and a hashed one ("ED"), the default of
// minisign today.
const (
	vectorKey  = "untrusted comment: minisign public key: 315C37D375D6E94B\nRWRL6dZ10zdcMU5CwhN5460H2b3JKY9+oHa3TmYHc0iGlY2/UZWPrxOi\n"
	vectorData = "#!/bin/sh\necho phei plugin\n"
	vectorEd   = "untrusted comment: signature from minisign secret key\nRWRL6dZ10zdcMTox2JUudK63ReZGZof7At2PUoQk4RADtXXUEXzIQTRV6saaLYbqWwKb9WctyjUE667fDioIf3tzVci17L/T+QQ=\ntrusted comment: timestamp:1764000000\tfile:phei-driver-test\nprl6TAO5+ASqpoqZHA0mZeDLaX9955D6Lb1HHX32dstbZ2nf6FLH15dZIcC41nBJAsR8kIMXJ+itKlGMV91lCg==\n"
	vectorED   = "untrusted comment: signature from minisign secret key\nRURL6dZ10zdcMU/9uInOxK50YieKz8fBgxe4UQBHMT+Q2x42fv5i+K+yg+u3flA/VbOgLco40d3tICT+0ysqBPcZBL1Um8qf8gI=\ntrusted comment: timestamp:1764000000\tfile:phei-driver-test\thashed\nDpoHsHhUB6nZ3iCJlz2P3GALiE40tG/kX3JdTUoRjr9bJ6R5coicW73M3Ejq1WB6GdHxmt7NoODsaInfGEm1CQ==\n"
)

func TestMinisignVectors(t *testing.T) {
	key, err := ParsePublicKey(vectorKey)
	if err != nil {
		t.Fatal(err)
	}
	if key.String() != "315C37D375D6E94B" {
		t.Fatalf("key id %s", key)
	}
	for name, sig := range map[string]string{"Ed": vectorEd, "ED": vectorED} {
		k, comment, err := verifySignature([]PublicKey{key}, []byte(vectorData), []byte(sig))
		if err != nil || k.String() != key.String() || !strings.HasPrefix(comment, "timestamp:1764000000\tfile:phei-driver-test") {
			t.Errorf("%s: %v %s %q", name, err, k, comment)
		}
		if _, _, err := verifySignature([]PublicKey{key}, []byte(vectorData+" "), []byte(sig)); err == nil || !strings.Contains(err.Error(), "does not match the binary") {
			t.Errorf("%s: changed data: %v", name, err)
		}
		forged := strings.Replace(sig, "file:phei-driver-test", "file:phei-driver-evil", 1)
		if _, _, err := verifySignature([]PublicKey{key}, []byte(vectorData), []byte(forged)); err == nil || !strings.Contains(err.Error(), "trusted comment") {
			t.Errorf("%s: changed trusted comment: %v", name, err)
		}
	}
	other := newTestKey(t)
	if _, _, err := verifySignature([]PublicKey{other.pub}, []byte(vectorData), []byte(vectorED)); err == nil || !strings.Contains(err.Error(), "315C37D375D6E94B, which is not in plugin_keys") {
		t.Fatalf("unknown key: %v", err)
	}
	for _, bad := range []string{"", "RWRL6dZ10zdc", "untrusted comment: x\n" + base64.StdEncoding.EncodeToString(make([]byte, 42))} {
		if _, err := ParsePublicKey(bad); err == nil {
			t.Errorf("took key %q", bad)
		}
	}
	if _, err := parseSignature([]byte("untrusted comment: x\nRURL\ntrusted comment: y\nzz\n")); err == nil {
		t.Error("took a broken signature")
	}
}

// testKey signs as `minisign -S` does.
type testKey struct {
	pub  PublicKey
	priv ed25519.PrivateKey
}

func newTestKey(t *testing.T) testKey {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k := testKey{pub: PublicKey{Key: pub}, priv: priv}
	_, _ = rand.Read(k.pub.ID[:])
	return k
}

func (k testKey) line() string {
	return base64.StdEncoding.EncodeToString(append(append([]byte("Ed"), k.pub.ID[:]...), k.pub.Key...))
}

func (k testKey) sign(data []byte, comment string) []byte {
	h := blake2b.Sum512(data)
	sig := ed25519.Sign(k.priv, h[:])
	global := ed25519.Sign(k.priv, append(append([]byte(nil), sig...), comment...))
	raw := append(append([]byte("ED"), k.pub.ID[:]...), sig...)
	return fmt.Appendf(nil, "untrusted comment: signature from minisign secret key\n%s\ntrusted comment: %s\n%s\n",
		base64.StdEncoding.EncodeToString(raw), comment, base64.StdEncoding.EncodeToString(global))
}

var (
	echoOnce sync.Once
	echoBin  []byte
	echoErr  error
)

// echoPlugin is the example plugin, built once.
func echoPlugin(t *testing.T) []byte {
	if testing.Short() {
		t.Skip("builds a plugin")
	}
	echoOnce.Do(func() {
		dir, err := os.MkdirTemp("", "phei-echo-")
		if err != nil {
			echoErr = err
			return
		}
		defer os.RemoveAll(dir)
		out, err := exec.Command("go", "build", "-o", filepath.Join(dir, "echo"), "gitlab.autonubil.net/czeumer/phei/examples/phei-driver-echo").CombinedOutput()
		if err != nil {
			echoErr = fmt.Errorf("%v\n%s", err, out)
			return
		}
		echoBin, echoErr = os.ReadFile(filepath.Join(dir, "echo"))
	})
	if echoErr != nil {
		t.Fatal(echoErr)
	}
	return echoBin
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// write puts a file into dir with a modification time later than any
// before, as a copy into the plugin directory would.
var clock = time.Now()

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Second)
	if err := os.Chtimes(path, clock, clock); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestOnlySignedPluginsStart(t *testing.T) {
	bin := echoPlugin(t)
	key, stranger := newTestKey(t), newTestKey(t)
	dir, execDir := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "phei-driver-echo")
	var logs syncBuffer
	h := New(&config.Config{PluginDir: dir, PluginExecDir: execDir, PluginKeys: []string{key.line()}, Drivers: echoOn},
		slog.New(slog.NewTextHandler(&logs, nil)), nil)
	t.Cleanup(h.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// Unsigned: refused.
	write(t, path, bin)
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := h.Get("echo"); ok || !strings.Contains(logs.String(), "not signed: phei-driver-echo.minisig is missing") {
		t.Fatalf("an unsigned plugin started:\n%s", logs.String())
	}
	// Signed by a key phei does not trust: refused.
	write(t, path+SignatureSuffix, stranger.sign(bin, "x"))
	eventually(t, "the refusal", func() bool { return strings.Contains(logs.String(), "which is not in plugin_keys") })
	if _, _, ok := h.Get("echo"); ok {
		t.Fatal("a plugin signed by a stranger started")
	}
	// Signed properly: the new signature alone has it start.
	write(t, path+SignatureSuffix, key.sign(bin, "echo 0.1.0"))
	eventually(t, "the plugin", func() bool { _, _, ok := h.Get("echo"); return ok })
	if want := "signed=\"" + key.pub.String() + " (echo 0.1.0)\""; !strings.Contains(logs.String(), want) {
		t.Fatalf("log lacks %s:\n%s", want, logs.String())
	}
	// It ran from a checked copy, which is gone once it started.
	if left, _ := os.ReadDir(execDir); len(left) != 0 {
		t.Fatalf("left in the exec dir: %v", left)
	}

	// A changed binary with the old signature: refused, and the running
	// generation stays.
	_, _, _ = h.Get("echo")
	first := h.current(path)
	changed := append(append([]byte(nil), bin...), "trailing bytes"...)
	write(t, path, changed)
	eventually(t, "the second refusal", func() bool { return strings.Contains(logs.String(), "does not match the binary") })
	if h.current(path) != first {
		t.Fatal("the running plugin was replaced by an unsigned one")
	}
	// Signed, it replaces the running one.
	write(t, path+SignatureSuffix, key.sign(changed, "echo 0.1.1"))
	eventually(t, "the reload", func() bool { c := h.current(path); return c != nil && c != first })
}

func TestUnsignedPluginsStartWithoutKeys(t *testing.T) {
	bin := echoPlugin(t)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "phei-driver-echo"), bin)
	var logs syncBuffer
	h := New(&config.Config{PluginDir: dir, Drivers: echoOn}, slog.New(slog.NewTextHandler(&logs, nil)), nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := h.Get("echo"); !ok {
		t.Fatalf("not loaded:\n%s", logs.String())
	}
	if l := logs.String(); !strings.Contains(l, "plugin_keys is not set") || !strings.Contains(l, "signed=unsigned") {
		t.Fatalf("log:\n%s", l)
	}
	execDir := h.execDir
	h.Close()
	if _, err := os.Stat(execDir); !os.IsNotExist(err) {
		t.Fatalf("the private exec dir %s is still there", execDir)
	}
}

func TestKeysFromFiles(t *testing.T) {
	k := newTestKey(t)
	f := filepath.Join(t.TempDir(), "phei.pub")
	_ = os.WriteFile(f, []byte("untrusted comment: minisign public key\n"+k.line()+"\n"), 0o644)
	keys, err := LoadKeys([]string{k.line(), f})
	if err != nil || len(keys) != 2 || keys[1].String() != k.pub.String() {
		t.Fatalf("%v %v", keys, err)
	}
	if _, err := LoadKeys([]string{filepath.Join(t.TempDir(), "missing.pub")}); err == nil {
		t.Fatal("took a missing file")
	}
	// A bad key keeps phei from starting rather than run unchecked.
	h := New(&config.Config{PluginDir: t.TempDir(), PluginKeys: []string{"RWnope"}}, slog.New(slog.NewTextHandler(&syncBuffer{}, nil)), nil)
	if err := h.Start(context.Background()); err == nil {
		t.Fatal("started with a bad key")
	}
}

// echoOn is a config section that has phei start the echo plugin.
var echoOn = map[string]any{"echo": map[string]any{}}
