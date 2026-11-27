package plugins

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/blake2b"
)

// Plugins are signed with minisign (https://jedisct1.github.io/minisign/):
//
//	minisign -G -p phei-plugins.pub -s phei-plugins.key
//	minisign -S -s phei-plugins.key -m phei-driver-slack
//
// which writes phei-driver-slack.minisig next to the binary.

// PublicKey is a minisign public key.
type PublicKey struct {
	ID  [8]byte
	Key ed25519.PublicKey
}

// String is the key id as minisign prints it.
func (k PublicKey) String() string { return fmt.Sprintf("%016X", binary.LittleEndian.Uint64(k.ID[:])) }

// ParsePublicKey reads a minisign public key: the base64 line, or the whole
// .pub file with its comment.
func ParsePublicKey(s string) (PublicKey, error) {
	var line string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "untrusted comment:") {
			line = l
			break
		}
	}
	b, err := base64.StdEncoding.DecodeString(line)
	if err != nil || len(b) != 2+8+ed25519.PublicKeySize || string(b[:2]) != "Ed" {
		return PublicKey{}, errors.New("not a minisign public key")
	}
	var k PublicKey
	copy(k.ID[:], b[2:10])
	k.Key = ed25519.PublicKey(b[10:])
	return k, nil
}

// LoadKeys reads the keys of plugin_keys: each a key itself or the path to
// a .pub file.
func LoadKeys(entries []string) ([]PublicKey, error) {
	var keys []PublicKey
	for _, e := range entries {
		k, err := ParsePublicKey(e)
		if err != nil {
			b, rerr := os.ReadFile(e)
			if rerr != nil {
				return nil, fmt.Errorf("plugin key %q: neither a minisign key nor a readable file: %w", e, rerr)
			}
			if k, err = ParsePublicKey(string(b)); err != nil {
				return nil, fmt.Errorf("plugin key %s: %w", e, err)
			}
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// signature is a parsed .minisig file.
type signature struct {
	alg            string // "Ed": over the data; "ED": over its BLAKE2b-512 hash
	keyID          [8]byte
	sig            []byte
	trustedComment string
	global         []byte // over sig and the trusted comment
}

func parseSignature(b []byte) (signature, error) {
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	if len(lines) < 4 || !strings.HasPrefix(lines[0], "untrusted comment:") {
		return signature{}, errors.New("not a minisign signature")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[1]))
	if err != nil || len(raw) != 2+8+ed25519.SignatureSize {
		return signature{}, errors.New("not a minisign signature")
	}
	tc, ok := strings.CutPrefix(lines[2], "trusted comment: ")
	if !ok {
		return signature{}, errors.New("minisign signature without a trusted comment")
	}
	global, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[3]))
	if err != nil || len(global) != ed25519.SignatureSize {
		return signature{}, errors.New("minisign signature with a broken global signature")
	}
	s := signature{alg: string(raw[:2]), sig: raw[10:], trustedComment: tc, global: global}
	copy(s.keyID[:], raw[2:10])
	if s.alg != "Ed" && s.alg != "ED" {
		return signature{}, fmt.Errorf("unknown minisign algorithm %q", s.alg)
	}
	return s, nil
}

// verifySignature checks sigFile over data against keys and returns the
// key that signed it and the signature's trusted comment.
func verifySignature(keys []PublicKey, data, sigFile []byte) (PublicKey, string, error) {
	s, err := parseSignature(sigFile)
	if err != nil {
		return PublicKey{}, "", err
	}
	for _, k := range keys {
		if !bytes.Equal(k.ID[:], s.keyID[:]) {
			continue
		}
		msg := data
		if s.alg == "ED" {
			h := blake2b.Sum512(data)
			msg = h[:]
		}
		if !ed25519.Verify(k.Key, msg, s.sig) {
			return PublicKey{}, "", fmt.Errorf("the signature by key %s does not match the binary", k)
		}
		if !ed25519.Verify(k.Key, append(append([]byte(nil), s.sig...), s.trustedComment...), s.global) {
			return PublicKey{}, "", fmt.Errorf("the trusted comment of the signature by key %s was changed", k)
		}
		return k, s.trustedComment, nil
	}
	return PublicKey{}, "", fmt.Errorf("signed with key %016X, which is not in plugin_keys", binary.LittleEndian.Uint64(s.keyID[:]))
}
