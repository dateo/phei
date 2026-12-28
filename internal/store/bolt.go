// Package store keeps phei's state in a bbolt file.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.etcd.io/bbolt"

	"github.com/dateo/phei/drivers/webpush"
	"github.com/dateo/phei/internal/broker"
	"github.com/dateo/phei/internal/mcpserver"
	"github.com/dateo/phei/internal/settings"
	"github.com/dateo/phei/internal/teams"
	"github.com/dateo/phei/internal/tokens"
	"github.com/dateo/phei/internal/usage"
)

// schemaVersion is bumped when records change incompatibly.
const schemaVersion = "1"

var (
	bucketMeta      = []byte("meta")
	bucketRuns      = []byte("runs")
	bucketQuestions = []byte("questions")
	bucketTokens    = []byte("tokens")
	bucketSettings  = []byte("settings")
	bucketSessions  = []byte("mcp_sessions")
	bucketUsage     = []byte("usage")
	bucketTeams     = []byte("teams")
	bucketTasks     = []byte("tasks")
	bucketPush      = []byte("push_subscriptions")
	bucketPlaybooks = []byte("playbooks")
	keyVersion      = []byte("version")
)

// ErrLocked means another process has the file open.
var ErrLocked = errors.New("state file is in use by another phei")

// Bolt implements broker.Store.
type Bolt struct {
	db *bbolt.DB
}

var (
	_ broker.Store           = (*Bolt)(nil)
	_ tokens.Store           = (*Bolt)(nil)
	_ settings.Store         = (*Bolt)(nil)
	_ mcpserver.SessionStore = (*Bolt)(nil)
	_ usage.Store            = (*Bolt)(nil)
	_ webpush.Store          = (*Bolt)(nil)
)

// Open opens or creates the state file at path. It fails with ErrLocked if
// another process holds it, rather than waiting.
func Open(path string) (*Bolt, error) {
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: time.Second})
	if errors.Is(err, bbolt.ErrTimeout) {
		return nil, fmt.Errorf("%s: %w", path, ErrLocked)
	}
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bbolt.Tx) error {
		for _, name := range [][]byte{bucketMeta, bucketRuns, bucketQuestions, bucketTokens, bucketSettings, bucketSessions, bucketUsage, bucketTeams, bucketTasks, bucketPush, bucketPlaybooks} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		meta := tx.Bucket(bucketMeta)
		switch v := meta.Get(keyVersion); {
		case v == nil:
			return meta.Put(keyVersion, []byte(schemaVersion))
		case string(v) != schemaVersion:
			return fmt.Errorf("state file has schema %s, this phei reads %s", v, schemaVersion)
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Bolt{db: db}, nil
}

func (s *Bolt) Apply(runs []broker.RunRecord, questions []broker.QuestionRecord, deleteRuns, deleteQuestions []string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		rb, qb := tx.Bucket(bucketRuns), tx.Bucket(bucketQuestions)
		for _, r := range runs {
			if err := put(rb, r.Run.ID, r); err != nil {
				return err
			}
		}
		for _, q := range questions {
			if err := put(qb, q.Question.ID, q); err != nil {
				return err
			}
		}
		for _, id := range deleteRuns {
			if err := rb.Delete([]byte(id)); err != nil {
				return err
			}
		}
		for _, id := range deleteQuestions {
			if err := qb.Delete([]byte(id)); err != nil {
				return err
			}
		}
		return nil
	})
}

func put(b *bbolt.Bucket, id string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.Put([]byte(id), data)
}

func (s *Bolt) Load() (runs []broker.RunRecord, questions []broker.QuestionRecord, err error) {
	err = s.db.View(func(tx *bbolt.Tx) error {
		if err := tx.Bucket(bucketRuns).ForEach(func(k, v []byte) error {
			var r broker.RunRecord
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("run %s: %w", k, err)
			}
			runs = append(runs, r)
			return nil
		}); err != nil {
			return err
		}
		return tx.Bucket(bucketQuestions).ForEach(func(k, v []byte) error {
			var q broker.QuestionRecord
			if err := json.Unmarshal(v, &q); err != nil {
				return fmt.Errorf("question %s: %w", k, err)
			}
			questions = append(questions, q)
			return nil
		})
	})
	return runs, questions, err
}

func (s *Bolt) PutToken(t tokens.Token) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return put(tx.Bucket(bucketTokens), t.ID, t) })
}

func (s *Bolt) DeleteToken(id string) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket(bucketTokens).Delete([]byte(id)) })
}

func (s *Bolt) LoadTokens() (out []tokens.Token, err error) {
	err = s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketTokens).ForEach(func(k, v []byte) error {
			var t tokens.Token
			if err := json.Unmarshal(v, &t); err != nil {
				return fmt.Errorf("token %s: %w", k, err)
			}
			out = append(out, t)
			return nil
		})
	})
	return out, err
}

func (s *Bolt) PutSettings(user string, v settings.Settings) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return put(tx.Bucket(bucketSettings), user, v) })
}

func (s *Bolt) LoadSettings() (map[string]settings.Settings, error) {
	out := map[string]settings.Settings{}
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketSettings).ForEach(func(k, v []byte) error {
			var st settings.Settings
			if err := json.Unmarshal(v, &st); err != nil {
				return fmt.Errorf("settings of %s: %w", k, err)
			}
			out[string(k)] = st
			return nil
		})
	})
	return out, err
}

func (s *Bolt) PutSession(r mcpserver.SessionRecord) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return put(tx.Bucket(bucketSessions), r.ID, r) })
}

func (s *Bolt) GetSession(id string) (r mcpserver.SessionRecord, ok bool, err error) {
	err = s.db.View(func(tx *bbolt.Tx) error {
		v := tx.Bucket(bucketSessions).Get([]byte(id))
		if v == nil {
			return nil
		}
		ok = true
		return json.Unmarshal(v, &r)
	})
	return r, ok, err
}

func (s *Bolt) DeleteSession(id string) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket(bucketSessions).Delete([]byte(id)) })
}

// PruneSessions forgets session records made before t.
func (s *Bolt) PruneSessions(t time.Time) (int, error) {
	n := 0
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketSessions)
		var old [][]byte
		_ = b.ForEach(func(k, v []byte) error {
			var r mcpserver.SessionRecord
			if json.Unmarshal(v, &r) != nil || r.Created.Before(t) {
				old = append(old, append([]byte(nil), k...))
			}
			return nil
		})
		for _, k := range old {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		n = len(old)
		return nil
	})
	return n, err
}

func (s *Bolt) PutUsage(r usage.Record) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return put(tx.Bucket(bucketUsage), r.Key, r) })
}

func (s *Bolt) DeleteUsage(key string) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket(bucketUsage).Delete([]byte(key)) })
}

func (s *Bolt) LoadUsage() (out []usage.Record, err error) {
	err = s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketUsage).ForEach(func(k, v []byte) error {
			var r usage.Record
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("usage %q: %w", k, err)
			}
			out = append(out, r)
			return nil
		})
	})
	return out, err
}

func (s *Bolt) PutTeam(t teams.Team) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return put(tx.Bucket(bucketTeams), t.ID, t) })
}

func (s *Bolt) DeleteTeam(id string) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket(bucketTeams).Delete([]byte(id)) })
}

func (s *Bolt) LoadTeams() ([]teams.Team, error) { return loadAll[teams.Team](s, bucketTeams) }

func (s *Bolt) PutTask(t teams.Task) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return put(tx.Bucket(bucketTasks), t.ID, t) })
}

func (s *Bolt) DeleteTask(id string) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket(bucketTasks).Delete([]byte(id)) })
}

func (s *Bolt) LoadTasks() ([]teams.Task, error) { return loadAll[teams.Task](s, bucketTasks) }

func (s *Bolt) PutPlaybook(p teams.Playbook) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return put(tx.Bucket(bucketPlaybooks), p.ID, p) })
}

func (s *Bolt) DeletePlaybook(id string) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket(bucketPlaybooks).Delete([]byte(id)) })
}

func (s *Bolt) LoadPlaybooks() ([]teams.Playbook, error) {
	return loadAll[teams.Playbook](s, bucketPlaybooks)
}

func (s *Bolt) PutPushSubscription(p webpush.Subscription) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return put(tx.Bucket(bucketPush), p.ID, p) })
}

func (s *Bolt) DeletePushSubscription(id string) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket(bucketPush).Delete([]byte(id)) })
}

func (s *Bolt) LoadPushSubscriptions() ([]webpush.Subscription, error) {
	return loadAll[webpush.Subscription](s, bucketPush)
}

func loadAll[T any](s *Bolt, bucket []byte) (out []T, err error) {
	err = s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucket).ForEach(func(k, v []byte) error {
			var x T
			if err := json.Unmarshal(v, &x); err != nil {
				return fmt.Errorf("%s %q: %w", bucket, k, err)
			}
			out = append(out, x)
			return nil
		})
	})
	return out, err
}

func (s *Bolt) Close() error { return s.db.Close() }
