package microsoft

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// verifier checks the bearer token the Bot Connector service puts on every
// activity it sends to the bot, as the Bot Framework authentication spec
// requires: an RS256 JWT from the Bot Framework issuer for our app id,
// signed by a published key endorsed for the activity's channel, whose
// serviceurl claim matches the activity.
type verifier struct {
	openIDURL string
	issuer    string
	audience  string
	http      *http.Client

	mu      sync.Mutex
	keys    map[string]jwk
	fetched time.Time
}

type jwk struct {
	Kid          string   `json:"kid"`
	Kty          string   `json:"kty"`
	N            string   `json:"n"`
	E            string   `json:"e"`
	Endorsements []string `json:"endorsements"`
}

var errUnauthorized = errors.New("unauthorized")

// verify checks the Authorization header of an activity from channelID
// with the given serviceURL.
func (v *verifier) verify(ctx context.Context, authorization, channelID, serviceURL string) error {
	raw, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok || raw == "" {
		return fmt.Errorf("%w: no bearer token", errUnauthorized)
	}
	var claims jwt.MapClaims
	_, err := jwt.ParseWithClaims(raw, &claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		key, err := v.key(ctx, kid)
		if err != nil {
			return nil, err
		}
		if len(key.Endorsements) > 0 && !slices.Contains(key.Endorsements, channelID) {
			return nil, fmt.Errorf("key %s is not endorsed for channel %q", kid, channelID)
		}
		return key.public()
	},
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(v.audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(5*time.Minute),
	)
	if err != nil {
		return fmt.Errorf("%w: %v", errUnauthorized, err)
	}
	claimed, _ := claims["serviceurl"].(string)
	if claimed == "" {
		claimed, _ = claims["serviceUrl"].(string)
	}
	if !strings.EqualFold(strings.TrimSuffix(claimed, "/"), strings.TrimSuffix(serviceURL, "/")) {
		return fmt.Errorf("%w: serviceurl claim %q does not match the activity's %q", errUnauthorized, claimed, serviceURL)
	}
	return nil
}

// key returns the signing key kid, refreshing the key set once a day and
// when an unknown kid shows up (at most every five minutes).
func (v *verifier) key(ctx context.Context, kid string) (jwk, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	k, ok := v.keys[kid]
	stale := time.Since(v.fetched) > 24*time.Hour
	if ok && !stale {
		return k, nil
	}
	if !ok && !stale && time.Since(v.fetched) < 5*time.Minute {
		return jwk{}, fmt.Errorf("unknown signing key %q", kid)
	}
	keys, err := v.fetch(ctx)
	if err != nil {
		if ok {
			return k, nil // keep using what we have
		}
		return jwk{}, err
	}
	v.keys, v.fetched = keys, time.Now()
	if k, ok = keys[kid]; !ok {
		return jwk{}, fmt.Errorf("unknown signing key %q", kid)
	}
	return k, nil
}

func (v *verifier) fetch(ctx context.Context) (map[string]jwk, error) {
	var meta struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := getJSON(ctx, v.http, v.openIDURL, &meta); err != nil {
		return nil, fmt.Errorf("openid configuration: %w", err)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := getJSON(ctx, v.http, meta.JWKSURI, &set); err != nil {
		return nil, fmt.Errorf("signing keys: %w", err)
	}
	keys := map[string]jwk{}
	for _, k := range set.Keys {
		if k.Kty == "RSA" {
			keys[k.Kid] = k
		}
	}
	return keys, nil
}

func (k jwk) public() (*rsa.PublicKey, error) {
	n, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil {
		return nil, err
	}
	e, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil {
		return nil, err
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}, nil
}

func getJSON(ctx context.Context, c *http.Client, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
