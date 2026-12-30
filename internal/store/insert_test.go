package store

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The metadata has an expression of its own in an INSERT (metaExpr). On Postgres
// that is a cast to jsonb, which breaks the value of another column when it is
// not in the place of metadata; SQLite would not notice.
func TestMetadataHasItsPlaceInInserts(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	insert := regexp.MustCompile(`INSERT INTO (\w+)\s*\(([^)]*)\)\s*VALUES \(([^)]*metaExpr\(\)[^)]*)\)`)
	split := func(s string) []string {
		list := strings.Split(s, ",")
		for i := range list {
			list[i] = strings.TrimSpace(list[i])
		}
		return list
	}
	found := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range insert.FindAllStringSubmatch(string(src), -1) {
			found++
			cols, vals := split(m[2]), split(m[3])
			if len(cols) != len(vals) {
				t.Errorf("%s: INSERT INTO %s has %d columns and %d values", f, m[1], len(cols), len(vals))
				continue
			}
			for i, c := range cols {
				if (c == "metadata") != strings.Contains(vals[i], "metaExpr()") {
					t.Errorf("%s: INSERT INTO %s: %s gets %s", f, m[1], c, vals[i])
				}
			}
		}
	}
	if found < 2 { // CreateSandbox and the import
		t.Errorf("found %d inserts with metadata: does the pattern still fit?", found)
	}
}
