//go:build windows
// +build windows

package store

import (
	"bytes"
	"testing"
)

func TestDPAPIRoundTrip(t *testing.T) {
	plain := []byte(`{"AccessToken":"a","RefreshToken":"r"}`)
	blob, err := protect(plain, tokenEntropy)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, []byte("RefreshToken")) {
		t.Fatal("блоб содержит открытый текст")
	}
	got, err := unprotect(blob, tokenEntropy)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("%q, %v", got, err)
	}
	if _, err := unprotect(blob, []byte("чужая соль")); err == nil {
		t.Fatal("с другой энтропией расшифровываться не должно")
	}
}
