package bundle

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestIgnoreMatcherSharedCases checks the matcher against the cases the
// dashboard's folder upload is also tested against
// (internal/ui/jstests/folder-bundle.test.js), so both select the same files.
func TestIgnoreMatcherSharedCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/ignore-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name   string          `json:"name"`
		Ignore string          `json:"ignore"`
		Paths  map[string]bool `json:"paths"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ".shinyhubignore"), []byte(tc.Ignore), 0o600); err != nil {
				t.Fatal(err)
			}
			m, err := LoadIgnoreMatcher(dir)
			if err != nil {
				t.Fatal(err)
			}
			for path, want := range tc.Paths {
				if got := m.MatchesPath(path); got != want {
					t.Errorf("MatchesPath(%q) = %v, want %v", path, got, want)
				}
			}
		})
	}
}
