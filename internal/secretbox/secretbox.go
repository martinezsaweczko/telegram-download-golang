// Package secretbox encrypts small secrets at rest with AES-256-GCM.
//
// A sealed value is laid out as
//
//	version (1 byte) || nonce (12 bytes) || ciphertext || tag (16 bytes)
//
// The version byte names the key that sealed the value, so keys can be
// rotated later by keeping a box per version. It is authenticated together
// with the caller's associated data, which binds a ciphertext to its purpose
// and row (for example "telegram-session:<account key>"): a value copied to
// another row, or relabelled with another version, fails to open.
//
// Errors never contain key material, plaintext or ciphertext.
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
)

// KeySize is the required key length in bytes (AES-256).
const KeySize = 32

const (
	versionSize = 1
	nonceSize   = 12
	tagSize     = 16
	// minSealedSize is the length of a sealed empty plaintext.
	minSealedSize = versionSize + nonceSize + tagSize
)

var (
	// ErrKeySize reports a key that is not KeySize bytes long.
	ErrKeySize = errors.New("secretbox: key must be 32 bytes")
	// ErrInvalidVersion reports a key version of zero, which is reserved.
	ErrInvalidVersion = errors.New("secretbox: key version must be between 1 and 255")
	// ErrMalformed reports a value too short to be a sealed value.
	ErrMalformed = errors.New("secretbox: malformed sealed value")
	// ErrUnknownVersion reports a value sealed under a key version this box
	// does not hold.
	ErrUnknownVersion = errors.New("secretbox: sealed with an unknown key version")
	// ErrAuthentication reports that a value failed to authenticate: the key
	// is wrong, the value was tampered with, or the associated data differs.
	// GCM cannot tell these cases apart.
	ErrAuthentication = errors.New("secretbox: authentication failed (wrong key, tampered data or wrong associated data)")
)

// Box seals and opens values under one key version. It is safe for
// concurrent use.
type Box struct {
	version byte
	aead    cipher.AEAD
}

// New returns a Box for the given 32-byte key, labelled with version (1-255).
// The key is not retained: AES expands it into its own key schedule.
func New(key []byte, version byte) (*Box, error) {
	if len(key) != KeySize {
		return nil, ErrKeySize
	}
	if version == 0 {
		return nil, ErrInvalidVersion
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secretbox: creating cipher: %w", err)
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, fmt.Errorf("secretbox: creating GCM: %w", err)
	}
	return &Box{version: version, aead: aead}, nil
}

// Version returns the key version written in front of every sealed value.
func (b *Box) Version() byte { return b.version }

// Seal encrypts plaintext with a fresh random nonce and authenticates it
// together with ad and the version byte.
func (b *Box) Seal(plaintext, ad []byte) []byte {
	out := make([]byte, versionSize, minSealedSize+len(plaintext))
	out[0] = b.version
	// The nil nonce is required: NewGCMWithRandomNonce draws a random nonce
	// for every Seal and prepends it to the output.
	return b.aead.Seal(out, nil, plaintext, additionalData(b.version, ad)) //nolint:gosec // G407 false positive, see above
}

// Open authenticates and decrypts a value produced by Seal with the same
// associated data. On failure it returns nil and one of ErrMalformed,
// ErrUnknownVersion or ErrAuthentication.
func (b *Box) Open(sealed, ad []byte) ([]byte, error) {
	if len(sealed) < minSealedSize {
		return nil, ErrMalformed
	}
	if sealed[0] != b.version {
		return nil, ErrUnknownVersion
	}
	plaintext, err := b.aead.Open(nil, nil, sealed[versionSize:], additionalData(sealed[0], ad))
	if err != nil {
		// The cipher's error carries no detail worth keeping.
		return nil, ErrAuthentication
	}
	if plaintext == nil {
		plaintext = []byte{}
	}
	return plaintext, nil
}

// additionalData prefixes the caller's associated data with the version, so
// relabelling a value with another version fails authentication.
func additionalData(version byte, ad []byte) []byte {
	out := make([]byte, 0, versionSize+len(ad))
	out = append(out, version)
	return append(out, ad...)
}
