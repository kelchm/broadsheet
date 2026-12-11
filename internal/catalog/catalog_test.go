package catalog

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// idPattern is the shape of every shipped source ID. IDs are archive directory
// names and URL path segments, so provider-side characters (Freedom Forum has a
// "BRA^PE_JDC") must not leak into them.
var idPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func TestAll_ParsesAndIsWellFormed(t *testing.T) {
	entries, err := All()
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if len(entries) < 6 {
		t.Fatalf("catalog has %d entries, want at least the classic 6", len(entries))
	}
	seen := map[string]bool{}
	prefixes := map[string]string{}
	defaults := 0
	for _, e := range entries {
		if e.ID == "" || e.Name == "" || e.Provider == "" {
			t.Errorf("entry %+v missing required fields", e)
		}
		if seen[e.ID] {
			t.Errorf("duplicate catalog id %q", e.ID)
		}
		seen[e.ID] = true
		if !idPattern.MatchString(e.ID) {
			t.Errorf("catalog id %q is not lowercase alphanumerics and hyphens", e.ID)
		}
		if e.Provider == "freedomforum" {
			var c struct {
				Prefix string `json:"prefix"`
			}
			if err := json.Unmarshal(e.Config, &c); err != nil {
				t.Errorf("entry %q config: %v", e.ID, err)
			}
			key := strings.ToLower(c.Prefix)
			if other, dup := prefixes[key]; dup {
				t.Errorf("entries %q and %q share prefix %q", other, e.ID, c.Prefix)
			}
			prefixes[key] = e.ID
		}
		if e.Default {
			defaults++
		}
	}
	if defaults == 0 {
		t.Error("no default entries; a fresh install would have nothing enabled")
	}
}
