package postgres

import (
	"strings"
	"testing"

	"github.com/overmindv/content/internal/pkg/domain"
)

func TestCatalogTrigramEligibility(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		search string
		want   bool
	}{
		{"", false}, {"ал", false}, {"%%_", false}, {"a_b", false}, {`ab\c`, false},
		{"абв", true}, {"ABC", true}, {"a12%", true}, {`\abc`, true}, {"% a_b 100%", true},
	} {
		t.Run(tc.search, func(t *testing.T) {
			t.Parallel()
			if got := hasCatalogTrigram(tc.search); got != tc.want {
				t.Errorf("eligibility for %q = %v, want %v", tc.search, got, tc.want)
			}
			query, args := catalogQuery(domain.CatalogFilter{
				Search:   tc.search,
				PageSize: 20,
			}, nil)
			if got := strings.Contains(query, "i.title != ''"); got != tc.want {
				t.Errorf("partial index predicate for %q = %v", tc.search, got)
			}
			if tc.search == "" {
				return
			}
			if !strings.Contains(query, "i.title ILIKE") || args[1] != "%"+tc.search+"%" {
				t.Error("substring search changed its parameter or wildcard semantics")
			}
		})
	}
}
