// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package store

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/chacha20poly1305"
)

// Keyring holds the message keys read from the key file.
//
// The key file has one key per line, "v<N>:<64 hex characters>". The last
// line is the key new messages are sealed with; older lines stay so that
// messages sealed before a rotation can still be opened. Each sealed body
// starts with one byte naming the key version it was sealed under.
type Keyring struct {
	path    string
	mu      sync.RWMutex
	keys    map[byte][]byte
	current byte
}

// LoadKeyring reads the key file at path. It refuses a file other users can read.
func LoadKeyring(path string) (*Keyring, error) {
	k := &Keyring{path: path}
	if err := k.reload(); err != nil {
		return nil, err
	}
	return k, nil
}

// reload reads the key file again. It is called at start and whenever a body
// names a key version this process has not seen, which happens after
// `roundtable keys rotate` while the server is running.
func (k *Keyring) reload() error {
	info, err := os.Stat(k.path)
	if err != nil {
		return fmt.Errorf("key file: %w (run `roundtable init` first, or check you may read it)", err)
	}
	if info.Mode().Perm()&0o007 != 0 {
		return fmt.Errorf("key file %s can be read by any user (mode %o); run: chmod 0440 %s", k.path, info.Mode().Perm(), k.path)
	}
	f, err := os.Open(k.path)
	if err != nil {
		return fmt.Errorf("key file: %w", err)
	}
	defer f.Close()
	keys := map[byte][]byte{}
	var current byte
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		v, h, ok := strings.Cut(line, ":")
		if !ok || !strings.HasPrefix(v, "v") {
			return errors.New("key file: bad line, expected v<N>:<hex>")
		}
		n, err := strconv.Atoi(v[1:])
		if err != nil || n < 1 || n > 255 {
			return errors.New("key file: bad key version")
		}
		raw, err := hex.DecodeString(h)
		if err != nil || len(raw) != chacha20poly1305.KeySize {
			return errors.New("key file: each key must be 64 hex characters")
		}
		keys[byte(n)] = raw
		current = byte(n)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if current == 0 {
		return errors.New("key file holds no key")
	}
	k.mu.Lock()
	k.keys, k.current = keys, current
	k.mu.Unlock()
	return nil
}

// Seal encrypts plain with the current key. aad binds the body to its row
// (message id and channel id), so a body copied onto another row will not open.
func (k *Keyring) Seal(plain, aad []byte) ([]byte, error) {
	k.mu.RLock()
	ver, key := k.current, k.keys[k.current]
	k.mu.RUnlock()
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte{ver}, nonce...)
	return aead.Seal(out, nonce, plain, aad), nil
}

// Open decrypts a body sealed by Seal.
func (k *Keyring) Open(sealed, aad []byte) ([]byte, error) {
	if len(sealed) < 1+chacha20poly1305.NonceSizeX+chacha20poly1305.Overhead {
		return nil, errors.New("sealed body too short")
	}
	ver := sealed[0]
	k.mu.RLock()
	key, ok := k.keys[ver]
	k.mu.RUnlock()
	if !ok {
		if err := k.reload(); err != nil {
			return nil, err
		}
		k.mu.RLock()
		key, ok = k.keys[ver]
		k.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("message sealed with key v%d, which the key file no longer holds", ver)
		}
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	nonce := sealed[1 : 1+aead.NonceSize()]
	return aead.Open(nil, nonce, sealed[1+aead.NonceSize():], aad)
}

// Current returns the version new messages are sealed with.
func (k *Keyring) Current() byte {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.current
}

// NewKeyLine makes a fresh random key line for version v.
func NewKeyLine(v int) (string, error) {
	raw := make([]byte, chacha20poly1305.KeySize)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return fmt.Sprintf("v%d:%s\n", v, hex.EncodeToString(raw)), nil
}

// AppendKey adds a new key version to the key file and makes it current.
func (k *Keyring) AppendKey() (byte, error) {
	next := int(k.Current()) + 1
	if next > 255 {
		return 0, errors.New("key file already holds 255 versions")
	}
	line, err := NewKeyLine(next)
	if err != nil {
		return 0, err
	}
	f, err := os.OpenFile(k.path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return 0, fmt.Errorf("key file: %w", err)
	}
	if _, err := f.WriteString(line); err != nil {
		f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	return byte(next), k.reload()
}
