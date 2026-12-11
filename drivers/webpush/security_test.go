package webpush

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func configuredDriver(t *testing.T, client *http.Client) *Driver {
	t.Helper()
	d, err := New(Options{Dir: t.TempDir(), Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Configure(context.Background(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestDefaultClientOnlyReachesPublicAddresses: an endpoint is the user's
// to choose, so phei does not push to its own network for them.
func TestDefaultClientOnlyReachesPublicAddresses(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(srv.Close)
	d := configuredDriver(t, nil)
	br := newBrowser(t)
	if _, err := d.Subscribe("alice", srv.URL+"/x", br.p256dh(), br.authKey(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Test(context.Background(), "alice"); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("pushed to loopback: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("the loopback server was reached")
	}
	if err := PushClient().CheckRedirect(nil, nil); err != http.ErrUseLastResponse {
		t.Fatalf("redirects followed: %v", err)
	}
}

func TestIsPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2a00:1450:4001:80b::200a": true,
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "fe80::1": false, "fd00::1": false, "0.0.0.0": false, "::": false,
		"0.1.2.3": false, "100.64.0.1": false, "224.0.0.1": false, "ff02::1": false,
		"::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "255.255.255.255": false,
		"64:ff9b::a00:1": false,
	} {
		if got := isPublic(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s: public=%v", addr, got)
		}
	}
}

// TestRefusalHidesTheBody: what a push service answers is not passed on.
func TestRefusalHidesTheBody(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("internal-secret"))
	}))
	t.Cleanup(srv.Close)
	d := configuredDriver(t, srv.Client())
	br := newBrowser(t)
	if _, err := d.Subscribe("alice", srv.URL+"/x", br.p256dh(), br.authKey(), ""); err != nil {
		t.Fatal(err)
	}
	_, err := d.Test(context.Background(), "alice")
	if err == nil || !strings.Contains(err.Error(), "400") || strings.Contains(err.Error(), "internal-secret") {
		t.Fatalf("err = %v", err)
	}
}

// TestEndpointAloneDoesNotTakeOverABrowser: moving a browser to another
// user takes its keys too, which only the browser has.
func TestEndpointAloneDoesNotTakeOverABrowser(t *testing.T) {
	d := configuredDriver(t, nil)
	alice, mallory := newBrowser(t), newBrowser(t)
	if _, err := d.Subscribe("alice", "https://push.example/x", alice.p256dh(), alice.authKey(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Subscribe("mallory", "https://push.example/x", mallory.p256dh(), mallory.authKey(), ""); err == nil {
		t.Fatal("another user's endpoint taken with other keys")
	}
	if len(d.Subscriptions("alice")) != 1 || len(d.Subscriptions("mallory")) != 0 {
		t.Fatal("subscription moved")
	}
	// Alice herself may renew her browser's keys.
	if _, err := d.Subscribe("alice", "https://push.example/x", mallory.p256dh(), mallory.authKey(), ""); err != nil {
		t.Fatal(err)
	}
}

// TestPushThroughAProxy: an endpoint the proxy settings send through a
// proxy goes there, but literal internal addresses are still refused.
func TestPushThroughAProxy(t *testing.T) {
	var got string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.Host
		w.WriteHeader(http.StatusForbidden) // a CONNECT the proxy refuses
	}))
	defer proxy.Close()
	pu, _ := url.Parse(proxy.URL)
	c := pushClient(func(*url.URL) (*url.URL, error) { return pu, nil })
	if _, err := c.Post("https://push.example.com/x", "text/plain", nil); err == nil || got != "CONNECT push.example.com:443" {
		t.Fatalf("not sent through the proxy: %v, proxy saw %q", err, got)
	}
	got = ""
	for _, u := range []string{"https://127.0.0.1/x", "https://[::1]/x", "https://10.0.0.1/x", "https://localhost/x"} {
		if _, err := c.Post(u, "text/plain", nil); err == nil || !strings.Contains(err.Error(), "not a public address") || got != "" {
			t.Fatalf("%s through the proxy: %v (proxy saw %q)", u, err, got)
		}
	}
	direct := pushClient(func(*url.URL) (*url.URL, error) { return nil, nil })
	if _, err := direct.Post(proxy.URL, "text/plain", nil); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("direct to loopback: %v", err)
	}
}
