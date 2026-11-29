package login

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zalando/go-keyring"
)

// ErrNotLoggedIn means no login is kept for a server.
var ErrNotLoggedIn = errors.New("not logged in")

// Store keeps one login per server.
type Store interface {
	// Load returns the login kept for server, or ErrNotLoggedIn.
	Load(server string) (Token, error)
	// Save keeps t as the login for server.
	Save(server string, t Token) error
	// Delete forgets the login for server; forgetting none is not an error.
	Delete(server string) error
}

// Logins returns where this machine keeps its logins: the file FPLUS_LOGINS
// names, or else the keychain, with a private file in the user's
// configuration directory standing in where there is no keychain to use.
func Logins() (Store, error) {
	if path := os.Getenv("FPLUS_LOGINS"); path != "" {
		return loginFile(path), nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	return preferring{keychain{}, loginFile(filepath.Join(dir, "fplus", "logins.json"))}, nil
}

// locker is a Store whose renewals can be taken in turn, across processes.
type locker interface {
	lock() (unlock func(), err error)
}

// lock holds an exclusive lock on a file beside the logins until unlock,
// waiting for any other process holding it.
func (f loginFile) lock() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(string(f)), 0o700); err != nil {
		return nil, err
	}
	l, err := os.OpenFile(string(f)+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	// Waited on for a renewal's bound and a little more: never for ever.
	for deadline := time.Now().Add(RenewWait + RenewWait/6); ; {
		err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = l.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			_ = l.Close()
			return nil, fmt.Errorf("%w (another fplus has been renewing it for over %s)", ErrLapsed, RenewWait)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// lock is the file store's: the keychain's logins renew in turn by it too.
func (p preferring) lock() (func(), error) {
	if l, ok := p.second.(locker); ok {
		return l.lock()
	}
	return func() {}, nil
}

// loginFile is a Store in one JSON file that only its owner can read. It is
// what a machine with no usable keychain, such as a headless worker, falls
// back on.
type loginFile string

func (f loginFile) Load(server string) (Token, error) {
	logins, err := f.read()
	if err != nil {
		return Token{}, err
	}
	t, ok := logins[server]
	if !ok {
		return Token{}, ErrNotLoggedIn
	}
	t.copied = t.Home != "" && t.Home != f.home()
	return t, nil
}

func (f loginFile) Save(server string, t Token) error {
	logins, err := f.read()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(string(f)), 0o700); err != nil {
		return err
	}
	t.Home = f.home()
	logins[server] = t
	return f.write(logins)
}

// home names this file and the folder it is in: a copy of the folder
// (cp -R of a home, or onto another machine) is another folder, while a
// container mounting this one, whatever its hostname, is the same.
func (f loginFile) home() string {
	path, err := filepath.Abs(string(f))
	if err != nil {
		path = string(f)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Dir(path), &st); err != nil {
		return path
	}
	return fmt.Sprintf("%s@%d", path, st.Ino)
}

func (f loginFile) Delete(server string) error {
	logins, err := f.read()
	if err != nil {
		return err
	}
	delete(logins, server)
	return f.write(logins)
}

func (f loginFile) read() (map[string]Token, error) {
	logins := map[string]Token{}
	b, err := os.ReadFile(string(f))
	if errors.Is(err, os.ErrNotExist) {
		return logins, nil
	}
	if err != nil {
		return nil, err
	}
	return logins, json.Unmarshal(b, &logins)
}

// write replaces the file in one step, so a crash cannot leave half of one.
func (f loginFile) write(logins map[string]Token) error {
	if err := os.MkdirAll(filepath.Dir(string(f)), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(logins, "", "  ")
	if err != nil {
		return err
	}
	tmp := string(f) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, string(f))
}

// keychainService is what fplus's logins are filed under in the keychain.
const keychainService = "fplus"

// keychain is a Store in the operating system's keychain, where a login is
// encrypted with the user's own credentials.
type keychain struct{}

func (keychain) Load(server string) (Token, error) {
	secret, err := keyring.Get(keychainService, server)
	if errors.Is(err, keyring.ErrNotFound) {
		return Token{}, ErrNotLoggedIn
	}
	if err != nil {
		return Token{}, err
	}
	var t Token
	return t, json.Unmarshal([]byte(secret), &t)
}

func (keychain) Save(server string, t Token) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return keyring.Set(keychainService, server, string(b))
}

func (keychain) Delete(server string) error {
	if err := keyring.Delete(keychainService, server); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return err
	}
	return nil
}

// preferring is a Store that keeps logins in first, and in second on a
// machine where first cannot be used at all, as a keychain cannot when
// nobody is logged in at the machine.
type preferring struct{ first, second Store }

func (p preferring) Load(server string) (Token, error) {
	if t, err := p.first.Load(server); err == nil {
		return t, nil
	}
	return p.second.Load(server)
}

func (p preferring) Save(server string, t Token) error {
	if err := p.first.Save(server, t); err == nil {
		// A copy left in second from before first worked would outlive a
		// logout from first.
		return p.second.Delete(server)
	}
	return p.second.Save(server, t)
}

func (p preferring) Delete(server string) error {
	firstErr := p.first.Delete(server)
	if err := p.second.Delete(server); err != nil {
		return err
	}
	// first failing matters only if it still holds the login; otherwise it
	// is just a store that cannot be used here.
	if _, err := p.first.Load(server); err == nil {
		return firstErr
	}
	return nil
}
