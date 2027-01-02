package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goivr/internal/store"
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

// `import --replace` reloads a list under the same name: the leads of the
// previous upload go, the list and its INTERESTED_1 leads stay, and the new CSV
// becomes the content of the list.
func TestImportReplaceEmptiesTheListAndKeepsTheInterestedLead(t *testing.T) {
	a := newTestApp(t)
	dir := t.TempDir()
	first := writeCSV(t, dir, "first.csv", "phone,name\n600111222,Ana\n600111333,Bob\n")
	second := writeCSV(t, dir, "second.csv", "phone,name\n600111222,Ana\n600111444,Cris\n")

	out, err := runStandaloneCmd(t, newImportCmd(a),
		"--campaign", "promo", "--list", "2026-06-01", "--create-list", "--create", first)
	if err != nil {
		t.Fatalf("first import: %v\n%s", err, out)
	}

	ctx := context.Background()
	c, err := a.st.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	l, err := a.st.ListByName(ctx, c.ID, "2026-06-01")
	if err != nil {
		t.Fatal(err)
	}
	leads, err := a.st.ListLeads(ctx, store.LeadFilter{CampaignID: c.ID, ListID: l.ID})
	if err != nil {
		t.Fatal(err)
	}
	var hot string
	for _, ld := range leads {
		if ld.Phone == "600111222" {
			hot = ld.Phone
			if err := a.st.CompleteLead(ctx, ld.ID, store.StateInterested, "uid-hot", true); err != nil {
				t.Fatal(err)
			}
		}
	}
	if hot == "" {
		t.Fatal("600111222 was not imported")
	}

	out, err = runStandaloneCmd(t, newImportCmd(a),
		"--campaign", "promo", "--list", "2026-06-01", "--replace", second)
	if err != nil {
		t.Fatalf("import --replace: %v\n%s", err, out)
	}
	if !strings.Contains(out, "leads removed by --replace: 1") {
		t.Errorf("output does not report the removal: %q", out)
	}
	if !strings.Contains(out, "inserted: 1") || !strings.Contains(out, "duplicates skipped: 1") {
		t.Errorf("output does not report the new number as inserted and the kept one as duplicate: %q", out)
	}

	rows, err := a.st.ListLeads(ctx, store.LeadFilter{CampaignID: c.ID, ListID: l.ID})
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]store.LeadState{}
	for _, r := range rows {
		states[r.Phone] = r.State
	}
	if _, ok := states["600111333"]; ok {
		t.Error("600111333 from the previous upload survived --replace")
	}
	if states["600111222"] != store.StateInterested {
		t.Errorf("the interested lead is %q, want INTERESTED_1", states["600111222"])
	}
	if states["600111444"] != store.StatePending {
		t.Errorf("the new number is %q, want PENDING", states["600111444"])
	}
}

// --dry-run reports what --replace would do without touching the list.
func TestImportReplaceDryRunWritesNothing(t *testing.T) {
	a := newTestApp(t)
	dir := t.TempDir()
	file := writeCSV(t, dir, "leads.csv", "600111222\n600111333\n")
	if out, err := runStandaloneCmd(t, newImportCmd(a),
		"--campaign", "promo", "--list", "l1", "--create-list", "--create", file); err != nil {
		t.Fatalf("seed import: %v\n%s", err, out)
	}

	out, err := runStandaloneCmd(t, newImportCmd(a),
		"--campaign", "promo", "--list", "l1", "--replace", "--dry-run", file)
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "would remove 2 leads") {
		t.Errorf("dry run output = %q, want the removal preview", out)
	}
	ctx := context.Background()
	c, err := a.st.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	l, err := a.st.ListByName(ctx, c.ID, "l1")
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := a.st.ListLeads(ctx, store.LeadFilter{CampaignID: c.ID, ListID: l.ID}); err != nil {
		t.Fatal(err)
	} else if len(rows) != 2 {
		t.Errorf("%d leads left after a dry run, want both", len(rows))
	}
}

// --replace on a list that does not exist yet is a silent no-op: there is
// nothing to clear, and --create-list creates it as usual.
func TestImportReplaceOnAMissingListIsANoOp(t *testing.T) {
	a := newTestApp(t)
	dir := t.TempDir()
	file := writeCSV(t, dir, "leads.csv", "600111222\n")
	out, err := runStandaloneCmd(t, newImportCmd(a),
		"--campaign", "promo", "--list", "fresh", "--replace", "--create-list", "--create", file)
	if err != nil {
		t.Fatalf("import --replace --create-list: %v\n%s", err, out)
	}
	if !strings.Contains(out, "leads removed by --replace: 0") || !strings.Contains(out, "inserted: 1") {
		t.Errorf("output = %q, want 0 removed and 1 inserted", out)
	}
}
