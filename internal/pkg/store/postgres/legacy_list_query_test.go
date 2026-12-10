package postgres

import (
	"reflect"
	"strings"
	"testing"

	"github.com/overmindv/content/internal/pkg/domain"
)

const legacyInjectionPayload = "'); SELECT pg_sleep(99); --"

func TestLegacyQueriesBindValues(t *testing.T) {
	t.Parallel()
	malicious := legacyInjectionPayload
	for _, query := range []sqlStatement{
		legacyItemsQuery(malicious),
		legacyTagsQuery([]string{malicious}, 10000),
		legacyAssetsQuery([]domain.ContentItem{{
			ID:                malicious,
			CurrentRevisionID: malicious,
		}}, 10000),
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

func TestLegacyRevisionQueryBindsOwnership(t *testing.T) {
	t.Parallel()
	malicious := legacyInjectionPayload
	for _, ids := range [][2]string{{malicious, "owner"}, {"material", malicious}} {
		sql, args := legacyRevisionsQuery(ids[0], ids[1]).Sql()
		if strings.Contains(sql, malicious) || !strings.Contains(sql, "legacy_budget") || !strings.Contains(sql, "LEFT JOIN") {
			t.Error("unsafe SQL or missing payload gate")
		}
		found := false
		for _, arg := range args {
			found = found || arg == malicious
		}
		if !found || strings.Count(sql, "created_by") < 3 || !strings.Contains(sql, "FETCH FIRST") {
			t.Error("missing bound ownership or row limit")
		}
	}
}
