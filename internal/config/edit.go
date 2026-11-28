package config

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// TokenEdit says what AddTokenHash did.
type TokenEdit struct {
	Created bool // the config file is new
	NewUser bool // the user is new
	User    string
}

// AddTokenHash puts hash under the token_sha256 of user in the config at
// path, keeping the file's comments. Without a file it writes a minimal
// config; a user that is not there is added with the inbox as their route.
// An empty user means the only user of the file.
func AddTokenHash(path, user, hash string) (TokenEdit, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if user == "" {
			return TokenEdit{}, errors.New("name the user (--user)")
		}
		return TokenEdit{Created: true, NewUser: true, User: user}, write(path, []byte(newConfig(user, hash)), 0o600)
	}
	if err != nil {
		return TokenEdit{}, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return TokenEdit{}, fmt.Errorf("%s: %w", path, err)
	}
	if len(doc.Content) == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return TokenEdit{}, fmt.Errorf("%s: not a phei config", path)
	}
	users := value(root, "users")
	if users == nil {
		users = &yaml.Node{Kind: yaml.SequenceNode}
		root.Content = append(root.Content, scalar("users"), users)
	}
	if users.Kind != yaml.SequenceNode {
		return TokenEdit{}, fmt.Errorf("%s: users is not a list", path)
	}
	var u *yaml.Node
	switch {
	case user != "":
		for _, n := range users.Content {
			if id := value(n, "id"); id != nil && id.Value == user {
				u = n
			}
		}
	case len(users.Content) == 1:
		u = users.Content[0]
		if id := value(u, "id"); id != nil {
			user = id.Value
		}
	case len(users.Content) == 0:
		return TokenEdit{}, fmt.Errorf("%s has no users yet: name one (--user)", path)
	default:
		return TokenEdit{}, fmt.Errorf("%s has several users: name one (--user)", path)
	}
	edit := TokenEdit{User: user}
	if u == nil {
		u = &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			scalar("id"), scalar(user),
			scalar("routes"), {Kind: yaml.SequenceNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Content: []*yaml.Node{scalar("driver"), scalar("inbox")}}}},
		}}
		users.Content = append(users.Content, u)
		edit.NewUser = true
	}
	hashes := value(u, "token_sha256")
	if hashes == nil {
		hashes = &yaml.Node{Kind: yaml.SequenceNode}
		// Right after the id, where people look for it.
		u.Content = append(u.Content[:2], append([]*yaml.Node{scalar("token_sha256"), hashes}, u.Content[2:]...)...)
	}
	if hashes.Kind != yaml.SequenceNode {
		return TokenEdit{}, fmt.Errorf("%s: token_sha256 of %s is not a list", path, user)
	}
	hashes.Content = append(hashes.Content, scalar(hash))

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return TokenEdit{}, err
	}
	st, _ := os.Stat(path)
	return edit, write(path, buf.Bytes(), st.Mode().Perm())
}

func value(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func scalar(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: s} }

// write replaces path atomically.
func write(path string, data []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".phei-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func newConfig(user, hash string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return fmt.Sprintf(`# phei configuration; phei.example.yaml in the repository shows every option.
# MCP, the web inbox and channel callbacks; on every interface, so agents in
# containers and on other machines reach it. 127.0.0.1:7777 keeps it local.
listen: ":7777"
# How people (answer links) and channels reach phei; default: this host's name.
# public_url: https://phei.example.org
# Signs answer links and inbox logins.
secret: %s
# Open questions, runs and user tokens survive restarts here.
state_file: ./phei.db
plugin_dir: ./plugins

users:
  - id: %s
    token_sha256:
      - %s
    routes:
      - driver: inbox
`, base64.RawURLEncoding.EncodeToString(b), user, hash)
}
