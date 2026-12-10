package postgres

import (
	"strings"
	"testing"
)

func TestChangedEditorialBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, base, proposed string
		want                 int
	}{
		{"unchanged", "same", "same", 0},
		{"insertion", "left right", "left new right", 4},
		{"deletion", "left new right", "left right", 4},
		{"replacement", "the old line", "the new line", 6},
		{"intervening text", "X" + strings.Repeat("a", 100) + "Y", "x" + strings.Repeat("a", 100) + "y", 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := changedEditorialBytes(tc.base, tc.proposed); got != tc.want {
				t.Fatalf("changed bytes = %d, want %d", got, tc.want)
			}
		})
	}
}
