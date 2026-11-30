package webpush

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Keys are the server's VAPID keys (RFC 8292): browsers subscribe to the
// public key, and push services take only messages signed with its private
// key. A new key pair makes every subscription useless, so the pair is kept
// in a file.
type Keys struct {
	priv *ecdsa.PrivateKey
	pub  []byte // uncompressed P-256 point, 65 bytes
}

// LoadOrCreateKeys reads the key pair in path, or makes one and writes it
// there (0600) if the file does not exist yet. created says which.
func LoadOrCreateKeys(path string) (k *Keys, created bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return createKeys(path)
	}
	if err != nil {
		return nil, false, err
	}
	k, err = parseKeys(b)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", path, err)
	}
	return k, false, nil
}

func createKeys(path string) (*Keys, bool, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, false, err
	}
	der, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, err
	}
	// O_EXCL: of two phei starting at once, one writes the file and the
	// other reads it.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		k, _, err := LoadOrCreateKeys(path)
		return k, false, err
	}
	if err != nil {
		return nil, false, err
	}
	err = pem.Encode(f, &pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return nil, false, err
	}
	k, err := keysOf(priv)
	return k, true, err
}

func parseKeys(b []byte) (*Keys, error) {
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, errors.New("no PEM key in the file")
	}
	var priv *ecdsa.PrivateKey
	switch block.Type {
	case "EC PRIVATE KEY":
		p, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		priv = p
	case "PRIVATE KEY":
		p, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		ec, ok := p.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("not an EC key")
		}
		priv = ec
	default:
		return nil, fmt.Errorf("unexpected PEM block %q", block.Type)
	}
	if priv.Curve != elliptic.P256() {
		return nil, errors.New("not a P-256 key")
	}
	return keysOf(priv)
}

func keysOf(priv *ecdsa.PrivateKey) (*Keys, error) {
	e, err := priv.PublicKey.ECDH()
	if err != nil {
		return nil, err
	}
	return &Keys{priv: priv, pub: e.Bytes()}, nil
}

// PublicKey is the public key as browsers take it for
// applicationServerKey: the uncompressed point, base64url without padding.
func (k *Keys) PublicKey() string { return base64.RawURLEncoding.EncodeToString(k.pub) }

// authorization is the Authorization header for a push to endpoint: a JWT
// for the push service's origin, signed with the private key (RFC 8292).
func (k *Keys) authorization(endpoint, subject string, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"aud": u.Scheme + "://" + u.Host,
		// At most 24 hours ahead, says the RFC; some services want less.
		"exp": now.Add(12 * time.Hour).Unix(),
		"sub": subject,
	})
	signed, err := tok.SignedString(k.priv)
	if err != nil {
		return "", err
	}
	return "vapid t=" + signed + ", k=" + k.PublicKey(), nil
}

// ecdhPublic parses a browser's p256dh key.
func ecdhPublic(b []byte) (*ecdh.PublicKey, error) { return ecdh.P256().NewPublicKey(b) }
