package textnorm

import "testing"

func TestNormalizeIsIdempotent(t *testing.T) {
	inputs := []string{
		"", "  ", "Miku", "ＭＩＫＵ", "初音　未来", "  a   b  ", "酒狐/Kitsune", "e\u0301", "É",
	}
	for _, in := range inputs {
		once := Normalize(in)
		twice := Normalize(once)
		if once != twice {
			t.Fatalf("not idempotent for %q: %q != %q", in, once, twice)
		}
	}
}

func TestNormalizeFoldsWidthAndCase(t *testing.T) {
	if got, want := Normalize("ＭＩＫＵ"), "miku"; got != want {
		t.Fatalf("fullwidth fold: got %q want %q", got, want)
	}
	if Normalize("Miku") != Normalize("miku") {
		t.Fatal("casefold mismatch")
	}
}

func TestNormalizeCollapsesWhitespace(t *testing.T) {
	if got, want := Normalize("  初音  未来 "), "初音 未来"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestNormalizePreservesCJK(t *testing.T) {
	if got, want := Normalize("初音ミク"), "初音ミク"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
