package crypt

import (
	"bytes"
	"encoding/base64"
	"testing"
)

func key(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }

func TestBox(t *testing.T) {
	a, err := New(key(1))
	if err != nil {
		t.Fatal(err)
	}
	sealed := a.Seal("token", "7/instagram")
	if got, err := a.Open(sealed, "7/instagram"); err != nil || got != "token" {
		t.Fatalf("%q %v", got, err)
	}
	if bytes.Contains(sealed, []byte("token")) || bytes.Equal(sealed, a.Seal("token", "7/instagram")) {
		t.Error("sealed text is readable or repeats")
	}
	if _, err := a.Open(sealed, "8/instagram"); err == nil {
		t.Error("opened under another person's label")
	}
	b, _ := New(key(2))
	if _, err := b.Open(sealed, "7/instagram"); err == nil {
		t.Error("opened with another key")
	}
	sealed[len(sealed)-1] ^= 1
	if _, err := a.Open(sealed, "7/instagram"); err == nil {
		t.Error("opened after being changed")
	}
	for _, k := range []string{"", "short", base64.StdEncoding.EncodeToString(make([]byte, 16))} {
		if _, err := New(k); err == nil {
			t.Errorf("accepted the key %q", k)
		}
	}
}
