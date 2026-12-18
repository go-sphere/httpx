package httpx

import "testing"

func TestParseRange(t *testing.T) {
	const size = 10
	for _, tc := range []struct {
		value       string
		first, last int64
		ok          bool
	}{
		{"bytes=0-0", 0, 0, true},
		{"bytes=2-4", 2, 4, true},
		{"bytes=2-", 2, 9, true},
		{"bytes=2-99", 2, 9, true}, // the end is clamped to the content
		{"bytes=-3", 7, 9, true},
		{"bytes=-99", 0, 9, true}, // a suffix longer than the content is all of it
		{"bytes= 2 - 4 ", 2, 4, true},
		{"bytes=10-", -1, 0, true}, // starts at the end
		{"bytes=99-100", -1, 0, true},
		{"bytes=-0", -1, 0, true},
		{"", 0, 0, false},
		{"bytes=", 0, 0, false},
		{"items=0-1", 0, 0, false},
		{"bytes=0-1,3-4", 0, 0, false}, // multi-range is served whole
		{"bytes=4-2", 0, 0, false},
		{"bytes=a-b", 0, 0, false},
		{"bytes=+1-2", 0, 0, false},
		{"bytes=-", 0, 0, false},
		{"bytes=5", 0, 0, false},
		{"bytes=0-99999999999999999999", 0, 0, false}, // overflows int64
	} {
		first, last, ok := parseRange(tc.value, size)
		if ok != tc.ok || (ok && (first != tc.first || (first >= 0 && last != tc.last))) {
			t.Errorf("parseRange(%q) = %d, %d, %t, want %d, %d, %t", tc.value, first, last, ok, tc.first, tc.last, tc.ok)
		}
	}
	if _, _, ok := parseRange("bytes=-1", 0); !ok {
		t.Error("a suffix range of empty content must be unsatisfiable, not ignored")
	}
}
