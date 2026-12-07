package secretbox_test

import (
	"bytes"
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"github.com/martinezsaweczko/telegram-download-golang/internal/secretbox"
)

func newKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, secretbox.KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return key
}

func newBox(t *testing.T, key []byte, version byte) *secretbox.Box {
	t.Helper()
	b, err := secretbox.New(key, version)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return b
}

func TestNewRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name    string
		key     []byte
		version byte
		wantErr error
	}{
		{name: "short key", key: make([]byte, 16), version: 1, wantErr: secretbox.ErrKeySize},
		{name: "long key", key: make([]byte, 33), version: 1, wantErr: secretbox.ErrKeySize},
		{name: "nil key", key: nil, version: 1, wantErr: secretbox.ErrKeySize},
		{name: "version zero", key: make([]byte, 32), version: 0, wantErr: secretbox.ErrInvalidVersion},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := secretbox.New(tt.key, tt.version); !errors.Is(err, tt.wantErr) {
				t.Fatalf("New() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestRoundTrip(t *testing.T) {
	box := newBox(t, newKey(t), 1)
	tests := []struct {
		name      string
		plaintext []byte
	}{
		{name: "empty", plaintext: []byte{}},
		{name: "short", plaintext: []byte("session")},
		{name: "binary", plaintext: bytes.Repeat([]byte{0, 1, 2, 255}, 1024)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ad := []byte("telegram-session:default")
			sealed := box.Seal(tt.plaintext, ad)
			if sealed[0] != box.Version() {
				t.Errorf("version prefix = %d, want %d", sealed[0], box.Version())
			}
			if len(tt.plaintext) > 0 && bytes.Contains(sealed, tt.plaintext) {
				t.Error("ciphertext contains the plaintext")
			}
			got, err := box.Open(sealed, ad)
			if err != nil {
				t.Fatalf("Open() error = %v", err)
			}
			if !bytes.Equal(got, tt.plaintext) {
				t.Errorf("Open() = %x, want %x", got, tt.plaintext)
			}
		})
	}
}

func TestSealUsesFreshNonces(t *testing.T) {
	box := newBox(t, newKey(t), 1)
	a := box.Seal([]byte("same"), nil)
	b := box.Seal([]byte("same"), nil)
	if bytes.Equal(a, b) {
		t.Fatal("two seals of the same plaintext are identical; nonce is not random")
	}
}

func TestOpenRejects(t *testing.T) {
	key := newKey(t)
	box := newBox(t, key, 1)
	plaintext := []byte("very secret session bytes")
	ad := []byte("telegram-session:default")
	sealed := box.Seal(plaintext, ad)

	flip := func(i int) []byte {
		c := bytes.Clone(sealed)
		c[i] ^= 0x01
		return c
	}

	tests := []struct {
		name    string
		box     *secretbox.Box
		sealed  []byte
		ad      []byte
		wantErr error
	}{
		{name: "wrong key", box: newBox(t, newKey(t), 1), sealed: sealed, ad: ad, wantErr: secretbox.ErrAuthentication},
		{name: "tampered ciphertext", box: box, sealed: flip(len(sealed) - 1), ad: ad, wantErr: secretbox.ErrAuthentication},
		{name: "tampered nonce", box: box, sealed: flip(1), ad: ad, wantErr: secretbox.ErrAuthentication},
		{name: "wrong associated data", box: box, sealed: sealed, ad: []byte("telegram-session:other"), wantErr: secretbox.ErrAuthentication},
		{name: "missing associated data", box: box, sealed: sealed, ad: nil, wantErr: secretbox.ErrAuthentication},
		{name: "other version byte", box: box, sealed: flip(0), ad: ad, wantErr: secretbox.ErrUnknownVersion},
		{name: "same key under another version", box: newBox(t, key, 2), sealed: sealed, ad: ad, wantErr: secretbox.ErrUnknownVersion},
		{name: "truncated", box: box, sealed: sealed[:10], ad: ad, wantErr: secretbox.ErrMalformed},
		{name: "empty", box: box, sealed: nil, ad: ad, wantErr: secretbox.ErrMalformed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.box.Open(tt.sealed, tt.ad)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Open() error = %v, want %v", err, tt.wantErr)
			}
			if got != nil {
				t.Errorf("Open() returned %d bytes on error, want nil", len(got))
			}
			if strings.Contains(err.Error(), string(plaintext)) {
				t.Errorf("error %q leaks the plaintext", err)
			}
		})
	}
}

func TestVersionByteIsAuthenticated(t *testing.T) {
	// A ciphertext re-labelled with another version must not open even with
	// a box that owns that version and the same key.
	key := newKey(t)
	v1 := newBox(t, key, 1)
	v2 := newBox(t, key, 2)
	sealed := v1.Seal([]byte("data"), nil)
	relabelled := bytes.Clone(sealed)
	relabelled[0] = 2
	if _, err := v2.Open(relabelled, nil); !errors.Is(err, secretbox.ErrAuthentication) {
		t.Fatalf("Open(relabelled) error = %v, want ErrAuthentication", err)
	}
}

func TestNewCopiesKey(t *testing.T) {
	key := newKey(t)
	box := newBox(t, key, 1)
	sealed := box.Seal([]byte("data"), nil)
	for i := range key {
		key[i] = 0
	}
	if _, err := box.Open(sealed, nil); err != nil {
		t.Fatalf("Open() after caller zeroed its key = %v, want nil", err)
	}
}
