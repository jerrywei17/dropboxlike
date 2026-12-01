package clientapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/zalando/go-keyring"
)

// Tokens in the OS keychain (design.md §9.3): macOS Keychain, Windows
// Credential Manager, or the Secret Service on Linux. Without one, they
// stay in credentials.json (0600) as before.

// Token stores, as recorded in Credentials.TokenStore.
const (
	TokenStoreKeychain = "keychain"
	TokenStoreFile     = "file"
	// tokenStoreLegacy is credentials.json of M1–M5b: tokens in the file,
	// moved to the keychain at the next refresh if there is one.
	tokenStoreLegacy = ""

	keyringService = "dropboxlike"
	keyringTimeout = time.Minute // unlocking may ask the user
)

// Keyring is the OS keychain. Tests replace it with SetKeyring.
type Keyring interface {
	Get(service, user string) (string, error)
	Set(service, user, secret string) error
	Delete(service, user string) error
}

var keychain Keyring = osKeyring{}

// SetKeyring replaces the OS keychain (tests) and returns a function that
// restores it.
func SetKeyring(k Keyring) (restore func()) {
	old := keychain
	keychain = k
	return func() { keychain = old }
}

// ErrKeychain wraps failures of the OS keychain.
var ErrKeychain = errors.New("OS keychain")

type osKeyring struct{}

// withTimeout runs a keychain call that may block (no Secret Service, a
// D-Bus that never answers) without blocking the client forever.
func withTimeout[T any](fn func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := fn()
		ch <- result{v, err}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-time.After(keyringTimeout):
		var zero T
		return zero, errors.New("no answer")
	}
}

func (osKeyring) Get(service, user string) (string, error) {
	return withTimeout(func() (string, error) { return keyring.Get(service, user) })
}

func (osKeyring) Set(service, user, secret string) error {
	_, err := withTimeout(func() (struct{}, error) { return struct{}{}, keyring.Set(service, user, secret) })
	return err
}

func (osKeyring) Delete(service, user string) error {
	_, err := withTimeout(func() (struct{}, error) { return struct{}{}, keyring.Delete(service, user) })
	return err
}

// secret is what goes into the keychain.
type secret struct {
	AccessToken       string `json:"access_token"`
	AccessExpiresUnix int64  `json:"access_expires_unix"`
	RefreshToken      string `json:"refresh_token"`
}

// keyringAccount names a config directory's entry: one machine can have
// several config directories.
func keyringAccount(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

func saveSecret(dir string, c *Credentials) error {
	b, err := json.Marshal(secret{c.AccessToken, c.AccessExpiresUnix, c.RefreshToken})
	if err != nil {
		return err
	}
	if err := keychain.Set(keyringService, keyringAccount(dir), string(b)); err != nil {
		return fmt.Errorf("%w: %v", ErrKeychain, err)
	}
	return nil
}

func loadSecret(dir string, c *Credentials) error {
	v, err := keychain.Get(keyringService, keyringAccount(dir))
	if err != nil {
		return fmt.Errorf("%w: read the token: %v (log in again, or with --token-store file)", ErrKeychain, err)
	}
	var s secret
	if err := json.Unmarshal([]byte(v), &s); err != nil {
		return fmt.Errorf("%w: unreadable entry: %v", ErrKeychain, err)
	}
	c.AccessToken, c.AccessExpiresUnix, c.RefreshToken = s.AccessToken, s.AccessExpiresUnix, s.RefreshToken
	return nil
}

func deleteSecret(dir string) error {
	err := keychain.Delete(keyringService, keyringAccount(dir))
	if err == nil || errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return fmt.Errorf("%w: %v", ErrKeychain, err)
}

// SaveNewCredentials stores the credentials of a fresh login. With store
// "auto" the tokens go to the keychain if there is one, else to the file;
// the store used is returned.
func SaveNewCredentials(dir string, c *Credentials, store string) (string, error) {
	switch store {
	case TokenStoreFile, TokenStoreKeychain:
		c.TokenStore = store
		return store, SaveCredentials(dir, c)
	case "auto", "":
		c.TokenStore = TokenStoreKeychain
		err := SaveCredentials(dir, c)
		if !errors.Is(err, ErrKeychain) {
			return TokenStoreKeychain, err
		}
		c.TokenStore = TokenStoreFile
		return TokenStoreFile, SaveCredentials(dir, c)
	}
	return "", fmt.Errorf("unknown token store %q: want auto, keychain or file", store)
}
