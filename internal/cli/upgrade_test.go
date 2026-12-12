// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package cli

import "testing"

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v0.2.0", "0.1.1", true}, {"0.1.10", "0.1.9", true}, {"v1.0.0", "0.9.9", true},
		{"0.1.1", "0.1.1", false}, {"v0.1.0", "0.1.1", false}, {"0.2.0", "dev", true},
	} {
		if got := newer(c.a, c.b); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}
