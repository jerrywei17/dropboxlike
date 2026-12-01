package clientapi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zalando/go-keyring"
)

type fakeKeyring struct {
	mu   sync.Mutex
	m    map[string]string
	fail bool
}

func (k *fakeKeyring) Get(service, user string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.fail {
		return "", errors.New("no secret service")
	}
	v, ok := k.m[service+"|"+user]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return v, nil
}

func (k *fakeKeyring) Set(service, user, secret string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.fail {
		return errors.New("no secret service")
	}
	k.m[service+"|"+user] = secret
	return nil
}

func (k *fakeKeyring) Delete(service, user string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.m[service+"|"+user]; !ok {
		return keyring.ErrNotFound
	}
	delete(k.m, service+"|"+user)
	return nil
}

func creds() *Credentials {
	return &Credentials{Server: "s:1", UserID: 7, DeviceID: "d", AccessToken: "acc", AccessExpiresUnix: 99, RefreshToken: "ref"}
}

func fileText(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, credentialsFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestKeychainStore(t *testing.T) {
	k := &fakeKeyring{m: map[string]string{}}
	defer SetKeyring(k)()
	dir := t.TempDir()

	store, err := SaveNewCredentials(dir, creds(), "auto")
	if err != nil || store != TokenStoreKeychain {
		t.Fatalf("auto with a keychain: %q %v", store, err)
	}
	if txt := fileText(t, dir); strings.Contains(txt, "ref") || strings.Contains(txt, "acc") || !strings.Contains(txt, `"token_store": "keychain"`) {
		t.Fatalf("tokens in the file: %s", txt)
	}
	c, err := LoadCredentials(dir)
	if err != nil || c.RefreshToken != "ref" || c.AccessToken != "acc" || c.AccessExpiresUnix != 99 || c.UserID != 7 {
		t.Fatalf("load: %+v %v", c, err)
	}
	if err := DeleteCredentials(dir); err != nil {
		t.Fatal(err)
	}
	if len(k.m) != 0 {
		t.Fatal("logout left the keychain entry")
	}
	if _, err := LoadCredentials(dir); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("after logout: %v", err)
	}

	// No keychain: auto falls back to the file; an explicit keychain fails.
	k.fail = true
	if store, err := SaveNewCredentials(dir, creds(), "auto"); err != nil || store != TokenStoreFile {
		t.Fatalf("auto without a keychain: %q %v", store, err)
	}
	if txt := fileText(t, dir); !strings.Contains(txt, `"refresh_token": "ref"`) {
		t.Fatalf("file store: %s", txt)
	}
	if _, err := SaveNewCredentials(t.TempDir(), creds(), TokenStoreKeychain); !errors.Is(err, ErrKeychain) {
		t.Fatalf("explicit keychain without one: %v", err)
	}
	// A keychain entry that cannot be read is an error, not a silent logout.
	k.fail = false
	dir2 := t.TempDir()
	if _, err := SaveNewCredentials(dir2, creds(), TokenStoreKeychain); err != nil {
		t.Fatal(err)
	}
	k.fail = true
	if _, err := LoadCredentials(dir2); !errors.Is(err, ErrKeychain) {
		t.Fatalf("unreadable keychain: %v", err)
	}
}

func TestLegacyCredentialsMove(t *testing.T) {
	k := &fakeKeyring{m: map[string]string{}}
	defer SetKeyring(k)()
	dir := t.TempDir()
	if err := SaveCredentials(dir, creds()); err != nil { // as written before M5c
		t.Fatal(err)
	}
	c, err := LoadCredentials(dir)
	if err != nil || c.RefreshToken != "ref" {
		t.Fatalf("legacy load: %+v %v", c, err)
	}
	c.RefreshToken = "rotated"
	if _, err := SaveNewCredentials(dir, c, "auto"); err != nil {
		t.Fatal(err)
	}
	if txt := fileText(t, dir); strings.Contains(txt, "rotated") {
		t.Fatalf("rotated token still in the file: %s", txt)
	}
	if c, err := LoadCredentials(dir); err != nil || c.RefreshToken != "rotated" {
		t.Fatalf("after moving: %+v %v", c, err)
	}
}
