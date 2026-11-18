package identity

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
)

func TestIssueReturns32ByteURLSafeTokenAndSHA256Digest(t *testing.T) {
	iss := NewSessionIssuer()

	token, digest, err := iss.Issue()
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}

	if strings.Contains(token, "=") {
		t.Errorf("token %q contains base64 padding, want unpadded base64url", token)
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		t.Fatalf("token %q is not unpadded base64url: %v", token, err)
	}
	if len(raw) != 32 {
		t.Errorf("token entropy = %d bytes, want 32", len(raw))
	}

	want := sha256.Sum256([]byte(token))
	if !bytes.Equal(digest, want[:]) {
		t.Errorf("Issue() digest = %x, want sha256(token) = %x", digest, want[:])
	}
	if len(digest) != sha256.Size {
		t.Errorf("digest length = %d, want %d", len(digest), sha256.Size)
	}
	if bytes.Contains(digest, []byte(token)) || bytes.Equal(digest, []byte(token)) {
		t.Error("digest derives from the plaintext token bytes in a recoverable way")
	}
}

func TestIssueTokensAreUnique(t *testing.T) {
	iss := NewSessionIssuer()

	seen := make(map[string]struct{}, 64)
	for i := 0; i < 64; i++ {
		token, _, err := iss.Issue()
		if err != nil {
			t.Fatalf("Issue() error = %v", err)
		}
		if _, dup := seen[token]; dup {
			t.Fatalf("Issue() returned duplicate token %q at iteration %d", token, i)
		}
		seen[token] = struct{}{}
	}
}

func TestDigestIsStable(t *testing.T) {
	iss := NewSessionIssuer()

	token, issued, err := iss.Issue()
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}

	first := iss.Digest(token)
	second := iss.Digest(token)

	if !bytes.Equal(first, second) {
		t.Fatalf("Digest() is not stable: %x vs %x", first, second)
	}
	if !bytes.Equal(first, issued) {
		t.Fatalf("Digest(token) = %x, want the digest returned by Issue() = %x", first, issued)
	}

	other, _, err := iss.Issue()
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}
	if bytes.Equal(iss.Digest(other), first) {
		t.Error("Digest() collides for two distinct tokens")
	}
}

func TestDigestOfUnknownTokenIsDerivedNotPanicking(t *testing.T) {
	iss := NewSessionIssuer()

	got := iss.Digest("token-that-was-never-issued")
	want := sha256.Sum256([]byte("token-that-was-never-issued"))
	if !bytes.Equal(got, want[:]) {
		t.Errorf("Digest(unknown) = %x, want %x", got, want[:])
	}
}
