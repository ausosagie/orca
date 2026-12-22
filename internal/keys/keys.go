// Package keys stores the keys that identify apps to Orca.
package keys

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// Prefix starts every key, so that Orca can tell its own keys from a provider's.
const Prefix = "orca_"

// ErrUnknownKey means that a key is missing, mistyped or deleted.
var ErrUnknownKey = errors.New("unknown app key")

// App is an app that has a key.
type App struct {
	Name string `json:"name"`
	// AllowCloud lets cloud models answer the app's requests. If a hand-edited
	// file loses this field, the app becomes local-only, which is the safe mistake.
	AllowCloud bool      `json:"allow_cloud"`
	Created    time.Time `json:"created"`
	// KeyHash is the SHA-256 hash of the key. The key itself is never stored, so
	// reading the file is not enough to use it. Keys are long and random, which
	// makes a slower password hash unnecessary.
	KeyHash string `json:"key_hash"`
}

// Store keeps apps in a file. It reads the file every time, so a running server
// notices changes made by another command. Two commands that change the file at
// the same moment can lose one of the changes. Apps and Identify are safe for
// concurrent use.
type Store struct {
	path string
	// found is set once the file has been read. If it then disappears, that is an
	// error, and not a sign that no keys were created. Deleting the last key
	// leaves an empty list in the file.
	found atomic.Bool
}

// NewStore returns a Store that uses the file at path. The file is created with
// the first key.
func NewStore(path string) *Store {
	return &Store{path: path}
}

// Apps returns every app that has a key, oldest first. A missing file means that
// there are none, unless this Store has read the file before. Then it is an error.
func (s *Store) Apps() ([]App, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) && !s.found.Load() {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.found.Store(true)
	var apps []App
	if err := json.Unmarshal(data, &apps); err != nil {
		return nil, fmt.Errorf("read app keys from %s: %w", s.path, err)
	}
	if apps == nil { // the file says null, which must not count as having no keys
		return nil, fmt.Errorf("read app keys from %s: want a list of apps, got null", s.path)
	}
	return apps, nil
}

// Identify returns the app that a key belongs to, or ErrUnknownKey. Until the
// first key is created, a request without a key gets an App with no name that may
// use the cloud.
func (s *Store) Identify(key string) (App, error) {
	apps, err := s.Apps()
	if err != nil {
		return App{}, err
	}
	if key == "" && len(apps) == 0 {
		return App{AllowCloud: true}, nil
	}
	hash := hashKey(key)
	for _, app := range apps {
		if app.KeyHash == hash {
			return app, nil
		}
	}
	return App{}, ErrUnknownKey
}

// Create adds an app and returns its key, which can't be recovered later.
func (s *Store) Create(name string, allowCloud bool) (key string, err error) {
	if name == "" {
		return "", errors.New("app name is empty")
	}
	apps, err := s.Apps()
	if err != nil {
		return "", err
	}
	for _, app := range apps {
		if app.Name == name {
			return "", fmt.Errorf("app %q already has a key", name)
		}
	}
	key = Prefix + rand.Text()
	apps = append(apps, App{
		Name:       name,
		AllowCloud: allowCloud,
		Created:    time.Now().UTC().Truncate(time.Second),
		KeyHash:    hashKey(key),
	})
	if err := s.save(apps); err != nil {
		return "", err
	}
	return key, nil
}

// Delete removes an app, and its key stops working.
func (s *Store) Delete(name string) error {
	apps, err := s.Apps()
	if err != nil {
		return err
	}
	for i, app := range apps {
		if app.Name == name {
			return s.save(append(apps[:i], apps[i+1:]...))
		}
	}
	return fmt.Errorf("no app is named %q", name)
}

// save replaces the file in one step, so a running server never reads half of
// it. Only the current user can read the result.
func (s *Store) save(apps []App) error {
	data, err := json.MarshalIndent(apps, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "keys-*.tmp") // readable only by this user
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // does nothing once the file has been renamed
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}
