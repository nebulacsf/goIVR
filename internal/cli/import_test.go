package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeCSV(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestCollectLeadsParsesEachFileSeparately(t *testing.T) {
	dir := t.TempDir()
	a := writeCSV(t, dir, "a.csv", "phone,name\n600111222,Ana\n600111333,Bob\n")
	// Its own header must be detected even though it is not the first file.
	b := writeCSV(t, dir, "b.csv", "telefono\n600111222,Ana\nnot-a-number\n")
	empty := writeCSV(t, dir, "empty.csv", "")

	results, err := collectLeads([]string{a, b, empty}, 6)
	if err != nil {
		t.Fatalf("collectLeads: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("got %d results, want 3", len(results))
	}
	if results[0].path != a || len(results[0].leads) != 2 || len(results[0].skipped) != 0 {
		t.Errorf("result 0 = %+v, want 2 leads and no skipped rows", results[0])
	}
	// The repeated number is kept here: cross-file de-duplication happens in the
	// store, and each file keeps its own malformed count.
	if len(results[1].leads) != 1 || results[1].leads[0].Phone != "600111222" {
		t.Errorf("result 1 leads = %+v, want the single 600111222", results[1].leads)
	}
	if len(results[1].skipped) != 1 || results[1].skipped[0] != "not-a-number" {
		t.Errorf("result 1 skipped = %v, want [not-a-number]", results[1].skipped)
	}
	if len(results[2].leads) != 0 || len(results[2].skipped) != 0 {
		t.Errorf("result 2 = %+v, want an empty file", results[2])
	}
}

func TestCollectLeadsReportsMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.csv")
	if _, err := collectLeads([]string{missing}, 6); err == nil {
		t.Fatal("collectLeads accepted a missing file")
	}
}

func TestLeadPathsMergesArgsAndFlags(t *testing.T) {
	dir := t.TempDir()
	a := writeCSV(t, dir, "a.csv", "600111222\n")
	b := writeCSV(t, dir, "b.csv", "600111333\n")

	paths, err := leadPaths([]string{a}, []string{b, a})
	if err != nil {
		t.Fatalf("leadPaths: %v", err)
	}
	want := []string{a, b}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("paths = %v, want %v (order kept, repeats dropped)", paths, want)
	}
}

func TestLeadPathsExpandsUnresolvedGlob(t *testing.T) {
	dir := t.TempDir()
	a := writeCSV(t, dir, "a.csv", "600111222\n")
	b := writeCSV(t, dir, "b.csv", "600111333\n")

	paths, err := leadPaths([]string{filepath.Join(dir, "*.csv")}, nil)
	if err != nil {
		t.Fatalf("leadPaths: %v", err)
	}
	if len(paths) != 2 || paths[0] != a || paths[1] != b {
		t.Fatalf("paths = %v, want [%s %s]", paths, a, b)
	}
}

func TestLeadPathsRejectsGlobWithoutMatches(t *testing.T) {
	pattern := filepath.Join(t.TempDir(), "*.csv")
	_, err := leadPaths([]string{pattern}, nil)
	if err == nil || !strings.Contains(err.Error(), "no files match") {
		t.Fatalf("err = %v, want a 'no files match' error", err)
	}
}

func TestLeadPathsIgnoresBlankEntries(t *testing.T) {
	paths, err := leadPaths([]string{"", "  "}, []string{})
	if err != nil {
		t.Fatalf("leadPaths: %v", err)
	}
	if len(paths) != 0 {
		t.Fatalf("paths = %v, want none", paths)
	}
}
