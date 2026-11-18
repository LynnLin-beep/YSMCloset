package app

import (
	"strings"
	"testing"
	"time"
)

func TestSystemClockUsesUTCMicroseconds(t *testing.T) {
	now := SystemClock{}.Now()
	if now.Location() != time.UTC {
		t.Fatalf("location=%v want UTC", now.Location())
	}
	if now.Nanosecond()%1000 != 0 {
		t.Fatalf("expected microsecond truncation, got %d ns", now.Nanosecond())
	}
}

func TestRandomIDGenShape(t *testing.T) {
	g := RandomIDGen{}
	seen := map[string]bool{}
	for i := 0; i < 256; i++ {
		id := g.NewID(PrefixModel)
		if !strings.HasPrefix(id, PrefixModel+"_") {
			t.Fatalf("id %q missing prefix", id)
		}
		if len(id) != len(PrefixModel)+1+26 {
			t.Fatalf("id %q unexpected length %d", id, len(id))
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}

func TestRandomIDGenWithoutPrefix(t *testing.T) {
	id := RandomIDGen{}.NewID("")
	if strings.Contains(id, "_") {
		t.Fatalf("unexpected separator in %q", id)
	}
	if len(id) != 26 {
		t.Fatalf("unexpected length %d", len(id))
	}
}
