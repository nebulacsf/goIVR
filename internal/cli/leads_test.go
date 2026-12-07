package cli

import (
	"strings"
	"testing"
)

func TestParseLeadsCSVWithHeaderAndSeparators(t *testing.T) {
	input := "phone,name\n" +
		"+34 600-123-456,Ana\n" +
		"(555) 987 6543,Bob\n" +
		"\n" +
		"not-a-number,Carol\n"
	leads, skipped, err := ParseLeadsCSV(strings.NewReader(input), 6)
	if err != nil {
		t.Fatalf("ParseLeadsCSV: %v", err)
	}
	if len(leads) != 2 {
		t.Fatalf("got %d leads, want 2: %+v", len(leads), leads)
	}
	// The header is not counted as a skipped row; the junk one is.
	if len(skipped) != 1 || skipped[0] != "not-a-number" {
		t.Fatalf("skipped = %v, want [not-a-number]", skipped)
	}
	if leads[0].Phone != "+34600123456" || leads[0].Name != "Ana" {
		t.Errorf("lead 0 = %+v, want +34600123456/Ana", leads[0])
	}
	if leads[1].Phone != "5559876543" || leads[1].Name != "Bob" {
		t.Errorf("lead 1 = %+v, want 5559876543/Bob", leads[1])
	}
}

func TestParseLeadsCSVWithoutHeaderOrName(t *testing.T) {
	leads, skipped, err := ParseLeadsCSV(strings.NewReader("5551112222\n5551113333\n"), 6)
	if err != nil {
		t.Fatalf("ParseLeadsCSV: %v", err)
	}
	if len(leads) != 2 || len(skipped) != 0 {
		t.Fatalf("leads=%d skipped=%d, want 2/0", len(leads), len(skipped))
	}
	if leads[0].Name != "" {
		t.Errorf("Name = %q, want empty", leads[0].Name)
	}
}

func TestParseLeadsCSVRejectsShortNumbers(t *testing.T) {
	leads, skipped, err := ParseLeadsCSV(strings.NewReader("123\n5551112222\n"), 6)
	if err != nil {
		t.Fatalf("ParseLeadsCSV: %v", err)
	}
	if len(leads) != 1 {
		t.Fatalf("leads = %d, want 1", len(leads))
	}
	if len(skipped) != 1 || skipped[0] != "123" {
		t.Fatalf("skipped = %v, want [123]", skipped)
	}
}

func TestParseLeadsCSVToleratesRaggedRows(t *testing.T) {
	leads, _, err := ParseLeadsCSV(strings.NewReader("phone,name,extra\n5551112222\n"), 6)
	if err != nil {
		t.Fatalf("ParseLeadsCSV: %v", err)
	}
	if len(leads) != 1 {
		t.Fatalf("leads = %d, want 1", len(leads))
	}
}

func TestNormalizePhone(t *testing.T) {
	cases := map[string]string{
		" +1 (555) 010-9999 ": "+15550109999",
		"555.010.8888":        "5550108888",
		"+34600123456":        "+34600123456",
		"600123456 ext 4":     "6001234564",
	}
	for in, want := range cases {
		got, ok := normalizePhone(in)
		if !ok || got != want {
			t.Errorf("normalizePhone(%q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}
	if _, ok := normalizePhone("no digits here"); ok {
		t.Error("a value without digits must be rejected")
	}
}
