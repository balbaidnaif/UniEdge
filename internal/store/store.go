package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/balbaidnaif/uniedge-agent/internal/config"
	bolt "go.etcd.io/bbolt"
)

var (
	ErrNotFound = errors.New("store: not found")
	ErrLocked   = errors.New("store: database is locked")
)

var (
	bucketFunctions = []byte("functions")
	bucketInstances = []byte("instances")
	bucketPolicies  = []byte("policies")
)

type Store struct {
	db *bolt.DB
}

// Option customizes Open behavior.
type Option func(*openOpts)

type openOpts struct {
	lockTimeout time.Duration
}

// WithLockTimeout caps how long Open waits for the BoltDB file lock. If the
// lock isn't acquired within d, Open returns ErrLocked. Used by CLI
// subcommands to fail fast when the daemon already holds the database.
// Daemon mode passes no options and blocks indefinitely.
func WithLockTimeout(d time.Duration) Option {
	return func(o *openOpts) { o.lockTimeout = d }
}

func Open(path string, opts ...Option) (*Store, error) {
	o := openOpts{}
	for _, opt := range opts {
		opt(&o)
	}
	boltOpts := &bolt.Options{Timeout: o.lockTimeout}
	db, err := bolt.Open(path, 0600, boltOpts)
	if err != nil {
		if errors.Is(err, bolt.ErrTimeout) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("open bolt db: %w", err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bucketFunctions, bucketInstances, bucketPolicies} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return fmt.Errorf("create bucket %s: %w", name, err)
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) PutFunction(fc config.FunctionConfig) error {
	if fc.FunctionID == "" {
		return errors.New("store: function_id is empty")
	}
	data, err := json.Marshal(fc)
	if err != nil {
		return fmt.Errorf("marshal function: %w", err)
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketFunctions).Put([]byte(fc.FunctionID), data)
	})
}

func (s *Store) GetFunction(id string) (config.FunctionConfig, error) {
	var fc config.FunctionConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bucketFunctions).Get([]byte(id))
		if raw == nil {
			return ErrNotFound
		}
		return json.Unmarshal(raw, &fc)
	})
	return fc, err
}

func (s *Store) ListFunctions() ([]config.FunctionConfig, error) {
	var out []config.FunctionConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketFunctions).ForEach(func(_, v []byte) error {
			var fc config.FunctionConfig
			if err := json.Unmarshal(v, &fc); err != nil {
				return err
			}
			out = append(out, fc)
			return nil
		})
	})
	return out, err
}

func (s *Store) DeleteFunction(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketFunctions).Delete([]byte(id))
	})
}

func (s *Store) PutInstance(inst config.Instance) error {
	if inst.InstanceID == "" {
		return errors.New("store: instance_id is empty")
	}
	data, err := json.Marshal(inst)
	if err != nil {
		return fmt.Errorf("marshal instance: %w", err)
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketInstances).Put([]byte(inst.InstanceID), data)
	})
}

func (s *Store) GetInstance(id string) (config.Instance, error) {
	var inst config.Instance
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bucketInstances).Get([]byte(id))
		if raw == nil {
			return ErrNotFound
		}
		return json.Unmarshal(raw, &inst)
	})
	return inst, err
}

func (s *Store) ListInstances() ([]config.Instance, error) {
	var out []config.Instance
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketInstances).ForEach(func(_, v []byte) error {
			var inst config.Instance
			if err := json.Unmarshal(v, &inst); err != nil {
				return err
			}
			out = append(out, inst)
			return nil
		})
	})
	return out, err
}

func (s *Store) DeleteInstance(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketInstances).Delete([]byte(id))
	})
}

func (s *Store) ListInstancesByFunction(functionID string) ([]config.Instance, error) {
	all, err := s.ListInstances()
	if err != nil {
		return nil, err
	}
	var out []config.Instance
	for _, inst := range all {
		if inst.FunctionID == functionID {
			out = append(out, inst)
		}
	}
	return out, nil
}
