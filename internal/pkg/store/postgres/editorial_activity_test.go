package postgres

import (
	"strings"
	"testing"
)

func TestChangedEditorialBytes(t *testing.T) {
	t.Parallel()

	const middle = 100
	tests := []struct {
		name     string
		base     string
		proposed string
		want     int
	}{
		{
			name:     "текст не изменился",
			base:     "same",
			proposed: "same",
		},
		{
			name:     "первое слово",
			proposed: "new",
			want:     3,
		},
		{
			name:     "вставка в середине",
			base:     "left right",
			proposed: "left new right",
			want:     4,
		},
		{
			name:     "удаление из середины",
			base:     "left new right",
			proposed: "left right",
			want:     4,
		},
		{
			name:     "замена в середине",
			base:     "the old line",
			proposed: "the new line",
			want:     6,
		},
		{
			name:     "между изменениями остался прежний текст",
			base:     "X" + strings.Repeat("a", middle) + "Y",
			proposed: "x" + strings.Repeat("a", middle) + "y",
			want:     204,
		},
		{
			name:     "кириллица считается в байтах",
			base:     "left right",
			proposed: "left ёright",
			want:     2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := changedEditorialBytes(tt.base, tt.proposed); got != tt.want {
				t.Fatalf("changed bytes = %d, want %d", got, tt.want)
			}
		})
	}
}
