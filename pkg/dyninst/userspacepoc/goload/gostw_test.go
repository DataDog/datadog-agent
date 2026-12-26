//go:build linux && (amd64 || arm64)

package goload

import "testing"

func TestGoMinor(t *testing.T) {
	for _, c := range []struct {
		v    string
		want int
	}{
		{"go1.27", 27},
		{"go1.23.4", 23},
		{"go1.28rc1", 28},
		{"go1.25.1 X:nocoverageredesign", 25},
		{"devel go1.28-0123abcd Mon Jan 1 2027", -1},
		{"go2.0", -1},
	} {
		if got := goMinor(c.v); got != c.want {
			t.Errorf("goMinor(%q) = %d, want %d", c.v, got, c.want)
		}
	}
}
