package source

import (
	"strings"
	"testing"
)

func TestByID(t *testing.T) {
	srcs := []Source{
		{ID: "ny-nyt", DisplayName: "The New York Times"},
		{ID: "dc-wp", DisplayName: "The Washington Post"},
	}
	if got := ByID(srcs, "ny-nyt"); got == nil || got.DisplayName != "The New York Times" {
		t.Errorf("ByID(ny-nyt) = %+v, want The New York Times", got)
	}
	if got := ByID(srcs, "does-not-exist"); got != nil {
		t.Errorf("ByID(does-not-exist) = %+v, want nil", got)
	}
}

func TestValidID(t *testing.T) {
	valid := []string{
		"a",
		"0",
		"ny-nyt",
		"ca-lat",
		"usat",
		"bra-pe-jdc",
		"paper-123-abc",
		strings.Repeat("a", MaxIDLength),
	}
	for _, id := range valid {
		if !ValidID(id) {
			t.Errorf("ValidID(%q) = false, want true", id)
		}
		if err := ValidateID(id); err != nil {
			t.Errorf("ValidateID(%q) unexpected error: %v", id, err)
		}
	}

	invalid := []string{
		"",
		"-",
		"-a",
		"a-",
		"a--b",
		"NY-NYT",
		"ny_nyt",
		"ny.nyt",
		"..",
		"../etc",
		"a/b",
		`a\b`,
		"bra^pe-jdc",
		"a b",
		".hidden",
		"lost+found",
		strings.Repeat("a", MaxIDLength+1),
	}
	for _, id := range invalid {
		if ValidID(id) {
			t.Errorf("ValidID(%q) = true, want false", id)
		}
		if err := ValidateID(id); err == nil {
			t.Errorf("ValidateID(%q) = nil, want error", id)
		}
	}
}
