package bytesize

import "testing"

func TestParse(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    int64
		wantErr bool
	}{
		{"minimum 16Mi", "16Mi", 16 << 20, false},
		{"512Mi", "512Mi", 512 << 20, false},
		{"1Gi", "1Gi", 1 << 30, false},
		{"lowercase gib with spaces", "  2 gib  ", 2 << 30, false},
		{"decimal 100MB", "100MB", 100_000_000, false},
		{"decimal 1G", "1G", 1_000_000_000, false},
		{"raw bytes", "16777216", 16 << 20, false},
		{"bytes suffix", "16777216B", 16 << 20, false},
		{"1Ti", "1Ti", 1 << 40, false},
		{"below min", "15Mi", 0, true},
		{"zero", "0", 0, true},
		{"negative", "-512Mi", 0, true},
		{"empty", "", 0, true},
		{"whitespace", "   ", 0, true},
		{"unknown unit", "512Xi", 0, true},
		{"fractional rejected", "1.5Gi", 0, true},
		{"overflow", "9999999999Ti", 0, true},
		{"garbage", "big", 0, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse("BROADSHEET_CACHE_MAX_SIZE", tc.raw, MinCacheBytes)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Parse(%q) = %d, nil; want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q) unexpected error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("Parse(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestFormat(t *testing.T) {
	if got := Format(512 << 20); got != "512Mi" {
		t.Errorf("Format(512Mi) = %q, want 512Mi", got)
	}
	if got := Format(2 << 30); got != "2Gi" {
		t.Errorf("Format(2Gi) = %q, want 2Gi", got)
	}
	if got := Format(64 << 10); got != "64Ki" {
		t.Errorf("Format(64Ki) = %q, want 64Ki", got)
	}
	if got := Format(100_000_000); got != "100000000B" {
		t.Errorf("Format(100MB) = %q, want 100000000B", got)
	}
}
