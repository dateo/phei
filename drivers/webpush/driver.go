// Package webpush is phei's channel for browser push notifications (Web
// Push: RFC 8030, 8291 and 8292). Users turn it on in the web inbox, once
// per browser; phei then pushes their agents' questions and runs there,
// with the answer buttons of yes/no and short choice questions right on the
// notification. It needs no account anywhere: the VAPID key pair it signs
// with is made on the first start and kept in a file.
package webpush

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/http/httpproxy"
	"unicode/utf8"

	"github.com/dateo/phei/pkg/driver"
)

// Name is the driver's name, in routes and the config.
const Name = "webpush"

// KeyFileName is the key file's name when the config names none.
const KeyFileName = "webpush-vapid.pem"

// MaxPerUser caps how many browsers one user can subscribe.
const MaxPerUser = 20

// Subscription is one browser of one user (a PushSubscription).
type Subscription struct {
	ID       string    `json:"id"`
	User     string    `json:"user"`
	Endpoint string    `json:"endpoint"`
	P256dh   string    `json:"p256dh"`
	Auth     string    `json:"auth"`
	Name     string    `json:"name"`
	Created  time.Time `json:"created"`
}

// Store keeps subscriptions across restarts.
type Store interface {
	PutPushSubscription(Subscription) error
	DeletePushSubscription(id string) error
	LoadPushSubscriptions() ([]Subscription, error)
}

var (
	// ErrInvalid is a subscription phei cannot push to.
	ErrInvalid = errors.New("invalid subscription")
	// ErrNotFound is a subscription the user does not have.
	ErrNotFound = errors.New("no such subscription")
)

// Config is the drivers.webpush section; all of it is optional.
type Config struct {
	// Subject is how push services can reach whoever runs phei: a mailto:
	// or https: URL. Default: public_url if it is https, else a mailto.
	Subject string `json:"subject"`
	// KeyFile holds the VAPID key pair; made on the first start. Relative
	// to Options.Dir.
	KeyFile string `json:"key_file"`
	// TTL is how long a push service keeps a message for a browser that is
	// offline (default 24h).
	TTL string `json:"ttl"`
}

// Options are what phei itself gives the driver.
type Options struct {
	// Dir is where the key file goes, and what a relative key_file is
	// relative to: a writable directory, such as the state file's.
	Dir       string
	PublicURL string
	Store     Store // nil: subscriptions are lost on restart
	Log       *slog.Logger
	// Client sends the pushes; nil means PushClient().
	Client *http.Client
	// Now is the clock, for tests.
	Now func() time.Time
}

// Driver pushes to browsers.
type Driver struct {
	driver.Base
	opts    Options
	keys    *Keys
	subject string
	ttl     time.Duration

	mu   sync.Mutex
	subs map[string]Subscription
}

// PushClient is the client pushes go out with by default. Endpoints come
// from browsers, that is from users, so it does not follow redirects, and
// it only connects to public addresses (checked on the address dialled,
// after DNS). An endpoint that HTTPS_PROXY (and NO_PROXY) sends through a
// proxy goes there instead: the proxy resolves the name, so only literal
// addresses can be checked; the proxy decides about the rest.
func PushClient() *http.Client {
	proxy := httpproxy.FromEnvironment().ProxyFunc()
	return pushClient(func(u *url.URL) (*url.URL, error) { return proxy(u) })
}

func pushClient(proxy func(*url.URL) (*url.URL, error)) *http.Client {
	transport := func(dial func(ctx context.Context, network, addr string) (net.Conn, error), viaProxy bool) *http.Transport {
		t := &http.Transport{
			DialContext:         dial,
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: 10 * time.Second,
			IdleConnTimeout:     90 * time.Second,
		}
		if viaProxy {
			t.Proxy = func(r *http.Request) (*url.URL, error) { return proxy(r.URL) }
		}
		return t
	}
	guarded := &net.Dialer{Timeout: 10 * time.Second, Control: publicOnly}
	direct := transport(guarded.DialContext, false)
	proxied := transport((&net.Dialer{Timeout: 10 * time.Second}).DialContext, true)
	return &http.Client{
		Timeout: 20 * time.Second,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			p, err := proxy(r.URL)
			if err != nil {
				return nil, err
			}
			if p == nil {
				return direct.RoundTrip(r)
			}
			if ip, err := netip.ParseAddr(strings.Trim(r.URL.Hostname(), "[]")); err == nil && !isPublic(ip) {
				return nil, fmt.Errorf("%s is not a public address", ip)
			}
			if strings.EqualFold(r.URL.Hostname(), "localhost") || strings.HasSuffix(strings.ToLower(r.URL.Hostname()), ".localhost") {
				return nil, fmt.Errorf("%s is not a public address", r.URL.Hostname())
			}
			return proxied.RoundTrip(r)
		}),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// notPublic are ranges netip has no predicate for that are no place for
// a push service either.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64, may lead anywhere
}

// publicOnly refuses connections to addresses that are not public:
// loopback, private, link-local, unspecified, multicast and the like.
func publicOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	if !isPublic(ip) {
		return fmt.Errorf("%s is not a public address", ip)
	}
	return nil
}

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
		ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// New loads the subscriptions of opts.Store; the keys come in Configure.
func New(opts Options) (*Driver, error) {
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	if opts.Client == nil {
		opts.Client = PushClient()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	d := &Driver{opts: opts, subs: map[string]Subscription{}}
	if opts.Store != nil {
		subs, err := opts.Store.LoadPushSubscriptions()
		if err != nil {
			return nil, fmt.Errorf("load push subscriptions: %w", err)
		}
		for _, s := range subs {
			d.subs[s.ID] = s
		}
	}
	return d, nil
}

func (d *Driver) Describe(context.Context) (driver.Info, error) {
	return driver.Info{
		Name: Name,
		// Yes/no and short choices are answered on the notification; the
		// rest opens the answer page. Not Secure: notifications show on
		// lock screens.
		Capabilities: driver.Capabilities{Buttons: true},
	}, nil
}

// Configure reads the drivers.webpush section and loads the key pair, or
// makes it on the first start.
func (d *Driver) Configure(_ context.Context, raw json.RawMessage) error {
	var c Config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return err
		}
	}
	d.ttl = 24 * time.Hour
	if c.TTL != "" {
		t, err := time.ParseDuration(c.TTL)
		if err != nil || t < 0 {
			return fmt.Errorf("ttl: %q is not a duration", c.TTL)
		}
		d.ttl = t
	}
	d.subject = c.Subject
	if d.subject == "" {
		d.subject = "mailto:phei@localhost"
		if strings.HasPrefix(d.opts.PublicURL, "https://") {
			d.subject = d.opts.PublicURL
		}
	}
	if !strings.HasPrefix(d.subject, "mailto:") && !strings.HasPrefix(d.subject, "https://") {
		return fmt.Errorf("subject must be a mailto: or https: URL, not %q", d.subject)
	}
	path := cmp.Or(c.KeyFile, KeyFileName)
	if !filepath.IsAbs(path) {
		path = filepath.Join(d.opts.Dir, path)
	}
	keys, created, err := LoadOrCreateKeys(path)
	if err != nil {
		return fmt.Errorf("vapid keys: %w", err)
	}
	if created {
		d.opts.Log.Info("made new web push keys", "file", path)
	}
	d.keys = keys
	return nil
}

// PublicKey is the key browsers subscribe with; empty before Configure.
func (d *Driver) PublicKey() string {
	if d.keys == nil {
		return ""
	}
	return d.keys.PublicKey()
}

// SubscriptionID is the id of the subscription with endpoint.
func SubscriptionID(endpoint string) string {
	sum := sha256.Sum256([]byte(endpoint))
	return hex.EncodeToString(sum[:8])
}

// Subscribe keeps a browser's subscription for user. A browser subscribed
// before for someone else now belongs to user, but only with the same keys:
// the endpoint alone does not take over another user's browser.
func (d *Driver) Subscribe(user, endpoint, p256dh, auth, name string) (Subscription, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || len(endpoint) > 2048 {
		return Subscription{}, fmt.Errorf("%w: the endpoint must be an https URL", ErrInvalid)
	}
	if k, err := b64(p256dh); err != nil || len(k) != 65 {
		return Subscription{}, fmt.Errorf("%w: p256dh is not a P-256 key", ErrInvalid)
	} else if _, err := ecdhPublic(k); err != nil {
		return Subscription{}, fmt.Errorf("%w: p256dh is not a P-256 key", ErrInvalid)
	}
	if a, err := b64(auth); err != nil || len(a) != 16 {
		return Subscription{}, fmt.Errorf("%w: auth must be 16 bytes", ErrInvalid)
	}
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > 100 {
		name = string([]rune(name)[:100])
	}
	s := Subscription{
		ID: SubscriptionID(endpoint), User: user, Endpoint: endpoint,
		P256dh: p256dh, Auth: auth, Name: name, Created: d.opts.Now().UTC(),
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	old, ok := d.subs[s.ID]
	if ok && old.User != user && !sameKeys(old, s) {
		return Subscription{}, fmt.Errorf("%w: this endpoint is subscribed already", ErrInvalid)
	}
	if ok && old.User == user {
		s.Created = old.Created
	} else if len(d.listLocked(user)) >= MaxPerUser {
		return Subscription{}, fmt.Errorf("%w: at most %d browsers per user; remove one first", ErrInvalid, MaxPerUser)
	}
	if d.opts.Store != nil {
		if err := d.opts.Store.PutPushSubscription(s); err != nil {
			return Subscription{}, err
		}
	}
	d.subs[s.ID] = s
	return s, nil
}

// sameKeys says whether a and b were made by the same browser.
func sameKeys(a, b Subscription) bool {
	ap, _ := b64(a.P256dh)
	bp, _ := b64(b.P256dh)
	aa, _ := b64(a.Auth)
	ba, _ := b64(b.Auth)
	return subtle.ConstantTimeCompare(ap, bp) == 1 && subtle.ConstantTimeCompare(aa, ba) == 1
}

// b64 decodes the base64url of browsers, with or without padding.
func b64(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

// Subscriptions are user's browsers, oldest first.
func (d *Driver) Subscriptions(user string) []Subscription {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.listLocked(user)
}

func (d *Driver) listLocked(user string) []Subscription {
	var out []Subscription
	for _, s := range d.subs {
		if s.User == user {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b Subscription) int { return cmp.Or(a.Created.Compare(b.Created), strings.Compare(a.ID, b.ID)) })
	return out
}

// Unsubscribe forgets one of user's browsers.
func (d *Driver) Unsubscribe(user, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s, ok := d.subs[id]; !ok || s.User != user {
		return ErrNotFound
	}
	return d.forgetLocked(id)
}

func (d *Driver) forgetLocked(id string) error {
	if d.opts.Store != nil {
		if err := d.opts.Store.DeletePushSubscription(id); err != nil {
			return err
		}
	}
	delete(d.subs, id)
	return nil
}

// message is what the service worker (static/sw.js) gets.
type message struct {
	// Type is a delivery's event, close (the question is settled: replace
	// its notification, if still shown) or test.
	Type  string `json:"type"`
	Tag   string `json:"tag"`
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	// URL opens on a click: the answer page, or the inbox. Relative, so it
	// is on whatever origin the browser subscribed on.
	URL string `json:"url"`
	// Answer is where the actions post {"value": ...} to.
	Answer  string   `json:"answer,omitempty"`
	Actions []action `json:"actions,omitempty"`
	// Urgent questions stay on screen until dealt with.
	Urgent bool `json:"urgent,omitempty"`
}

type action struct {
	ID    string          `json:"id"`
	Title string          `json:"title"`
	Value json.RawMessage `json:"value"`
}

// Deliver pushes d to every browser of its user. The ref names the user
// and the notification, which Close replaces.
func (d *Driver) Deliver(ctx context.Context, del driver.Delivery) (string, error) {
	user := del.Session.Principal
	m := render(del)
	sent, err := d.push(ctx, user, m, d.ttl, urgencyOf(del))
	if err != nil {
		return "", err
	}
	if sent == 0 {
		return "", fmt.Errorf("no browser of %s takes push notifications: turn them on under Settings in the web inbox", user)
	}
	kind := "r"
	if del.QuestionID != "" {
		kind = "q"
	}
	return kind + "|" + m.Tag + "|" + user, nil
}

// Close replaces a question's notification with how it was settled, on
// browsers that still show it. Runs' notifications stay.
func (d *Driver) Close(ctx context.Context, ref string, c driver.Close) error {
	parts := strings.SplitN(ref, "|", 3)
	if len(parts) != 3 || parts[0] != "q" {
		return nil
	}
	m := message{Type: "close", Tag: parts[1], Title: "Question settled", URL: "/"}
	switch c.Outcome {
	case driver.OutcomeAnswered:
		m.Title = "Answered"
		if c.AnsweredBy != "" {
			m.Body = "by " + c.AnsweredBy
			if c.AnsweredVia != "" {
				m.Body += " via " + c.AnsweredVia
			}
		}
	case driver.OutcomeExpired:
		m.Title = "Expired"
		m.Body = "The question timed out."
	case driver.OutcomeCancelled:
		m.Title = "Cancelled"
		m.Body = "The agent no longer needs an answer."
	}
	_, err := d.push(ctx, parts[2], m, time.Hour, "low")
	return err
}

// Test pushes a test notification to user's browsers and says how many
// took it.
func (d *Driver) Test(ctx context.Context, user string) (int, error) {
	return d.push(ctx, user, message{
		Type: "test", Tag: "phei-test", Title: "phei", URL: "/",
		Body: "Notifications work. Your agents' questions show up here.",
	}, 5*time.Minute, "normal")
}

func urgencyOf(del driver.Delivery) string {
	switch {
	case del.Event == driver.EventProgress:
		return "very-low"
	case del.Urgency == "high":
		return "high"
	case del.Urgency == "low":
		return "low"
	}
	return "normal"
}

// push sends m to each browser of user and says how many took it.
// Browsers that are gone are forgotten. An error means none took it for
// another reason than having none.
func (d *Driver) push(ctx context.Context, user string, m message, ttl time.Duration, urgency string) (int, error) {
	if d.keys == nil {
		return 0, errors.New("web push is not configured")
	}
	payload, err := fit(m)
	if err != nil {
		return 0, err
	}
	subs := d.Subscriptions(user)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		sent int
		errs []error
	)
	for _, s := range subs {
		wg.Go(func() {
			err := d.send(ctx, s, payload, ttl, urgency, topic(m.Tag))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			sent++
		})
	}
	wg.Wait()
	if sent == 0 && len(errs) > 0 {
		return 0, errors.Join(errs...)
	}
	for _, err := range errs {
		d.opts.Log.Warn("push failed", "user", user, "err", err)
	}
	return sent, nil
}

// errGone is a subscription the push service no longer knows.
var errGone = errors.New("subscription gone")

func (d *Driver) send(ctx context.Context, s Subscription, payload []byte, ttl time.Duration, urgency, topic string) error {
	ua, err := b64(s.P256dh)
	if err != nil {
		return err
	}
	auth, err := b64(s.Auth)
	if err != nil {
		return err
	}
	body, err := encrypt(payload, ua, auth)
	if err != nil {
		return err
	}
	authz, err := d.keys.authorization(s.Endpoint, d.subject, d.opts.Now())
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", authz)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", strconv.Itoa(int(ttl.Seconds())))
	req.Header.Set("Urgency", urgency)
	if topic != "" {
		req.Header.Set("Topic", topic)
	}
	resp, err := d.opts.Client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", host(s.Endpoint), err)
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		// The browser unsubscribed, or its subscription expired.
		d.mu.Lock()
		if cur, ok := d.subs[s.ID]; ok && cur.Endpoint == s.Endpoint {
			if err := d.forgetLocked(s.ID); err != nil {
				d.opts.Log.Warn("push subscription not forgotten", "id", s.ID, "err", err)
			}
		}
		d.mu.Unlock()
		d.opts.Log.Info("forgot gone push subscription", "user", s.User, "id", s.ID, "service", host(s.Endpoint))
		return fmt.Errorf("%s: %w", host(s.Endpoint), errGone)
	default:
		// What the service says stays in the debug log: the endpoint is
		// the user's to choose, and so would be what they get to read.
		d.opts.Log.Debug("push refused", "service", host(s.Endpoint), "status", resp.Status, "body", strings.TrimSpace(string(msg)))
		return fmt.Errorf("%s: %s", host(s.Endpoint), resp.Status)
	}
}

func host(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		return u.Host
	}
	return "push service"
}

// topic lets the push service replace a message still waiting for an
// offline browser with a newer one about the same thing: 32 characters of
// the base64url alphabet, as RFC 8030 wants.
func topic(tag string) string {
	if tag == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(tag))
	return base64.RawURLEncoding.EncodeToString(sum[:])[:32]
}

// fit marshals m, shortening its body until it fits a push.
func fit(m message) ([]byte, error) {
	for {
		b, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		if len(b) <= maxPlaintext {
			return b, nil
		}
		r := []rune(m.Body)
		if len(r) < 20 {
			return nil, errors.New("message too large for a push")
		}
		// JSON escaping can make a rune up to 12 bytes; cut generously.
		cut := max(len(r)-(len(b)-maxPlaintext)-1, len(r)/2)
		m.Body = string(r[:cut]) + "…"
	}
}

func agent(s driver.Session) string {
	return cmp.Or(s.Agent, "An agent")
}

// render turns a delivery into a notification.
func render(d driver.Delivery) message {
	if d.Event == driver.EventAsk {
		return renderQuestion(d)
	}
	m := message{Type: d.Event, Tag: d.RunID, URL: "/"}
	who := agent(d.Session)
	switch d.Event {
	case driver.EventStart:
		m.Title = who + " started"
	case driver.EventProgress:
		m.Title = who
		if d.Percent > 0 {
			m.Title += fmt.Sprintf(" · %.0f%%", d.Percent)
		}
	case driver.EventEnd:
		switch d.Status {
		case "success":
			m.Title = who + " is done"
		case "failure":
			m.Title = who + " failed"
		case "cancelled":
			m.Title = who + " stopped"
		default:
			m.Title = who + ": " + d.Status
		}
	default:
		m.Title = who
	}
	m.Body = strings.TrimSpace(strings.Join(nonEmpty(d.Title, d.Text), "\n"))
	m.Urgent = d.Urgency == "high" && d.Event == driver.EventEnd && d.Status == "failure"
	return m
}

func renderQuestion(d driver.Delivery) message {
	m := message{
		Type: driver.EventAsk, Tag: d.QuestionID, Title: agent(d.Session) + " asks",
		Body: d.Text, URL: "/", Urgent: d.Urgency == "high",
	}
	page, answer := answerPaths(d.AnswerURL)
	if page != "" {
		m.URL = page
	}
	switch d.Kind {
	case driver.KindConfirm:
		m.Actions = []action{
			{ID: "yes", Title: "Yes", Value: json.RawMessage("true")},
			{ID: "no", Title: "No", Value: json.RawMessage("false")},
		}
	case driver.KindChoice:
		for i, o := range d.Options {
			v, _ := json.Marshal(o.ID)
			m.Actions = append(m.Actions, action{ID: "o" + strconv.Itoa(i), Title: o.Label, Value: v})
		}
	}
	if len(m.Actions) > 0 && answer != "" {
		m.Answer = answer
	} else {
		m.Actions = nil
	}
	return m
}

// answerPaths turns an answer link (<public_url>/q/<id>?<signature>) into
// the page's path and that of its answer API, both relative: the browser
// may reach phei under another name than public_url.
func answerPaths(link string) (page, answer string) {
	u, err := url.Parse(link)
	if err != nil {
		return "", ""
	}
	id, ok := strings.CutPrefix(u.Path, "/q/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", ""
	}
	q := ""
	if u.RawQuery != "" {
		q = "?" + u.RawQuery
	}
	return "/q/" + id + q, "/api/link/" + id + "/answer" + q
}

func nonEmpty(ss ...string) []string {
	var out []string
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}
