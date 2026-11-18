package identity

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestHasherHashProducesArgon2idPHC(t *testing.T) {
	h := NewHasher()

	hash, err := h.Hash("correct horse battery staple")
	if err != nil {
		t.Fatalf("Hash() error = %v, want nil", err)
	}

	parts := strings.Split(hash, "$")
	if len(parts) != 6 {
		t.Fatalf("Hash() = %q, want 6 $-separated PHC fields", hash)
	}
	if parts[0] != "" {
		t.Errorf("PHC field[0] = %q, want empty (leading $)", parts[0])
	}
	if parts[1] != "argon2id" {
		t.Errorf("PHC field[1] = %q, want argon2id", parts[1])
	}
	if parts[2] != "v=19" {
		t.Errorf("PHC field[2] = %q, want v=19", parts[2])
	}
	if parts[3] != "m=65536,t=3,p=2" {
		t.Errorf("PHC field[3] = %q, want m=65536,t=3,p=2 (64 MiB, t=3, p=2)", parts[3])
	}

	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil {
		t.Fatalf("salt %q is not unpadded std base64: %v", parts[4], err)
	}
	if len(salt) != 16 {
		t.Errorf("salt length = %d, want 16", len(salt))
	}

	key, err := base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil {
		t.Fatalf("key %q is not unpadded std base64: %v", parts[5], err)
	}
	if len(key) != 32 {
		t.Errorf("key length = %d, want 32", len(key))
	}
}

func TestHasherVerifyRoundTrip(t *testing.T) {
	h := NewHasher()

	hash, err := h.Hash("s3cret-pw")
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}

	ok, err := h.Verify(hash, "s3cret-pw")
	if err != nil {
		t.Fatalf("Verify(correct) error = %v, want nil", err)
	}
	if !ok {
		t.Error("Verify(correct) = false, want true")
	}

	ok, err = h.Verify(hash, "s3cret-pW")
	if err != nil {
		t.Fatalf("Verify(wrong) error = %v, want nil (mismatch is not an error)", err)
	}
	if ok {
		t.Error("Verify(wrong) = true, want false")
	}
}

func TestHasherSaltsAreUnique(t *testing.T) {
	h := NewHasher()

	first, err := h.Hash("same-password")
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}
	second, err := h.Hash("same-password")
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}
	if first == second {
		t.Fatal("two hashes of the same password are identical; salt is not random")
	}
	for _, hash := range []string{first, second} {
		ok, err := h.Verify(hash, "same-password")
		if err != nil || !ok {
			t.Fatalf("Verify(%q) = (%v, %v), want (true, nil)", hash, ok, err)
		}
	}
}

func TestHasherVerifyRejectsMalformedHash(t *testing.T) {
	h := NewHasher()

	cases := map[string]string{
		"empty":        "",
		"plaintext":    "s3cret-pw",
		"wrong-algo":   "$argon2i$v=19$m=65536,t=3,p=2$c2FsdHNhbHRzYWx0c2FsdA$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5",
		"missing-part": "$argon2id$v=19$m=65536,t=3,p=2$c2FsdHNhbHRzYWx0c2FsdA",
		"extra-part":   "$argon2id$v=19$m=65536,t=3,p=2$c2FsdHNhbHRzYWx0c2FsdA$a2V5$extra",
		"bad-param":    "$argon2id$v=19$m=abc,t=3,p=2$c2FsdHNhbHRzYWx0c2FsdA$a2V5",
		"absent-param": "$argon2id$v=19$m=65536,t=3$c2FsdHNhbHRzYWx0c2FsdA$a2V5",
		"short-salt":   "$argon2id$v=19$m=65536,t=3,p=2$c2FsdA$a2V5a2V5",
		// A hostile hash row must not be able to demand gigabytes of memory or
		// minutes of CPU per login attempt.
		"absurd-memory": "$argon2id$v=19$m=999999999,t=3,p=2$c2FsdHNhbHRzYWx0c2FsdA$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5",
		"absurd-time":   "$argon2id$v=19$m=65536,t=100000,p=2$c2FsdHNhbHRzYWx0c2FsdA$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5",
	}

	for name, hash := range cases {
		t.Run(name, func(t *testing.T) {
			ok, err := h.Verify(hash, "s3cret-pw")
			if err == nil {
				t.Fatalf("Verify(%q) error = nil, want a parse error", hash)
			}
			if ok {
				t.Errorf("Verify(%q) = true, want false", hash)
			}
		})
	}
}

// The point of this test is anti-enumeration: a wrong password must cost the
// same order of magnitude as a right one, so login latency does not reveal
// whether the password matched.
func TestHasherVerifyWrongPasswordCostsComparableTime(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Argon2id timing measurement in -short mode")
	}
	h := NewHasher()

	hash, err := h.Hash("correct-pw")
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}

	measure := func(password string) time.Duration {
		best := time.Duration(1 << 62)
		for i := 0; i < 3; i++ {
			start := time.Now()
			if _, err := h.Verify(hash, password); err != nil {
				t.Fatalf("Verify() error = %v", err)
			}
			if d := time.Since(start); d < best {
				best = d
			}
		}
		return best
	}

	correct := measure("correct-pw")
	wrong := measure("wrong-pw")

	if correct <= 0 {
		t.Fatalf("correct-password verification measured %v, want > 0", correct)
	}
	ratio := float64(wrong) / float64(correct)
	if ratio < 1.0/3.0 || ratio > 3.0 {
		t.Errorf("wrong-password verify took %v vs correct %v (ratio %.2f), want within ±3x", wrong, correct, ratio)
	}
}
