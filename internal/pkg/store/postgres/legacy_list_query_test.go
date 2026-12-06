package postgres

import (
	"reflect"
	"strings"
	"testing"

	"github.com/overmindv/content/internal/pkg/domain"
)

func TestLegacyQueriesBindValues(t *testing.T) {
	t.Parallel()
	malicious := "'); SELECT pg_sleep(99); --"
	for _, query := range []sqlStatement{
		legacyItemsQuery(malicious),
		legacyTagsQuery([]string{malicious}, 10000),
		legacyAssetsQuery([]domain.ContentItem{{ID: malicious, CurrentRevisionID: malicious}}, 10000),
	} {
		sql, args := query.Sql()
		if strings.Contains(sql, malicious) || len(args) == 0 {
			t.Error("query did not bind values")
		}
		found := false
		for _, arg := range args {
			found = found || reflect.DeepEqual(arg, malicious) || reflect.DeepEqual(arg, []string{malicious})
		}
		if !found || !strings.Contains(sql, "legacy_budget") || !strings.Contains(sql, "LEFT JOIN") {
			t.Error("missing bound input or budget gate")
		}
	}
}
