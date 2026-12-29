package compiler

import (
	"slices"
	"testing"
	"unicode/utf8"
)

func TestTDFAAlphabet(t *testing.T) {
	ascii := newTDFAAlphabet(compileProg(t, "[a-z]"))
	if len(ascii.ends) != 0 || len(ascii.symbols) != MaxASCIIRune {
		t.Fatal("ASCII pattern should use only direct byte columns")
	}

	// The hundreds of disjoint letter ranges all take the same transition.
	letters := newTDFAAlphabet(compileProg(t, "\\p{L}"))
	if got := len(letters.symbols); got != MaxASCIIRune+2 {
		t.Fatalf("letter class has %d columns, want two beyond ASCII", got)
	}

	// Intersecting classes must still distinguish all four combinations.
	a := newTDFAAlphabet(compileProg(t, "[\\x{80}-\\x{900}][\\x{800}-\\x{ffff}]"))
	for _, r := range []rune{0x80, 0x7ff, 0x800, 0x900, 0x901, 0xffff, 0x10000, utf8.MaxRune} {
		i, _ := slices.BinarySearch(a.ends, r)
		rep := a.symbols[a.columns[i]]
		if (rep <= 0x900) != (r <= 0x900) || (rep >= 0x800 && rep <= 0xffff) != (r >= 0x800 && r <= 0xffff) {
			t.Errorf("%U classified as %U", r, rep)
		}
	}
}
