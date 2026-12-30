// Package crypt encrypts platform tokens before they reach the database.
package crypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
)

type Box struct{ aead cipher.AEAD }

// New takes a base64 key that decodes to 32 bytes (openssl rand -base64 32).
func New(key string) (*Box, error) {
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("TOKEN_KEY must be 32 random bytes in base64: run `openssl rand -base64 32`")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	return &Box{aead}, err
}

// Seal encrypts text. The label ties the result to its owner, so a value
// copied to another row will not open.
func (b *Box) Seal(text, label string) []byte {
	if text == "" {
		return nil
	}
	nonce := make([]byte, b.aead.NonceSize())
	rand.Read(nonce)
	return b.aead.Seal(nonce, nonce, []byte(text), []byte(label))
}

func (b *Box) Open(sealed []byte, label string) (string, error) {
	if len(sealed) == 0 {
		return "", nil
	}
	n := b.aead.NonceSize()
	if len(sealed) < n {
		return "", errors.New("sealed value is too short")
	}
	out, err := b.aead.Open(nil, sealed[:n], sealed[n:], []byte(label))
	return string(out), err
}
