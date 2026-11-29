package postgres

import (
	"context"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/overmindv/content/internal/adapter/postgres/generated/table"
	"github.com/overmindv/content/internal/pkg/domain"
)

var (
	contentAssets                  = table.ContentAssets.FromSchema("")
	contentCatalogClock            = table.ContentCatalogClock.FromSchema("")
	contentCatalogMaterials        = table.ContentCatalogMaterials.FromSchema("")
	contentCatalogVersions         = table.ContentCatalogVersions.FromSchema("")
	contentChangeProposalRevisions = table.ContentChangeProposalRevisions.FromSchema("")
	contentChangeProposals         = table.ContentChangeProposals.FromSchema("")
	contentChangeReviewAssignments = table.ContentChangeReviewAssignments.FromSchema("")
	contentChangeReviewDecisions   = table.ContentChangeReviewDecisions.FromSchema("")
	contentChangeReviewReplies     = table.ContentChangeReviewReplies.FromSchema("")
	contentChangeReviewThreads     = table.ContentChangeReviewThreads.FromSchema("")
	contentItemTopics              = table.ContentItemTopics.FromSchema("")
	contentItems                   = table.ContentItems.FromSchema("")
	contentMediaBindings           = table.ContentMediaBindings.FromSchema("")
	contentModerationAudit         = table.ContentModerationAudit.FromSchema("")
	contentProposalMergeCandidates = table.ContentProposalMergeCandidates.FromSchema("")
	contentReadConfirmations       = table.ContentReadConfirmations.FromSchema("")
	contentRevisions               = table.ContentRevisions.FromSchema("")
	contentTags                    = table.ContentTags.FromSchema("")
	outbox                         = table.Outbox.FromSchema("")

	contentTagsLookup = table.Tags.FromSchema("")

	// Фиксированные предикаты сохраняют применимость частичных индексов.
	draftState          = pg.NewEnumValue(string(domain.ContentStatusDraft))
	publishedState      = pg.NewEnumValue(string(domain.ContentStatusPublished))
	archivedState       = pg.NewEnumValue(string(domain.ContentStatusArchived))
	openProposalState   = pg.NewEnumValue("open")
	closedProposalState = pg.NewEnumValue("closed")
	mergedProposalState = pg.NewEnumValue("merged")
	sqlZero             = pg.RawInt("0")
	sqlOne              = pg.RawInt("1")
	sqlTwo              = pg.RawInt("2")
	sqlTrue             = pg.RawBool("TRUE")
	sqlFalse            = pg.RawBool("FALSE")

	statementTime = pg.TimestampzExp(pg.Func("statement_timestamp"))
	clockTime     = pg.TimestampzExp(pg.Func("clock_timestamp"))
	randomUUID    = pg.StringExp(pg.Func("gen_random_uuid"))
)

type sqlStatement interface {
	Sql() (string, []any)
}

func jetQueryRow(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, stmt sqlStatement) pgx.Row {
	sql, args := stmt.Sql()

	return db.QueryRow(ctx, sql, args...)
}

func jetQuery(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, stmt sqlStatement) (pgx.Rows, error) {
	sql, args := stmt.Sql()

	return db.Query(ctx, sql, args...)
}

func jetExec(ctx context.Context, db execer, stmt sqlStatement) (pgconn.CommandTag, error) {
	sql, args := stmt.Sql()

	return db.Exec(ctx, sql, args...)
}

func valueParam(value any) pg.Expression {
	return pg.Raw("#value", pg.RawArgs{"#value": value})
}

func uuidParam(id any) pg.StringExpression {
	return pg.CAST(valueParam(id)).AS_UUID()
}

func uuidArray(ids any) pg.Array[pg.StringExpression] {
	return pg.ArrayExp[pg.StringExpression](pg.CAST(valueParam(ids)).AS("uuid[]"))
}

func textArray(values []string) pg.Array[pg.StringExpression] {
	return pg.ArrayExp[pg.StringExpression](pg.CAST(valueParam(values)).AS("text[]"))
}

func scalar(stmt pg.SelectStatement) pg.Expression {
	return pg.CustomExpression(pg.Token("("), stmt, pg.Token(")"))
}

func statementTimeAfter(seconds int) pg.TimestampzExpression {
	interval := pg.CAST(pg.NewEnumValue("1 second")).AS_INTERVAL().
		MUL(pg.CAST(valueParam(seconds)).AS_INTEGER())

	return pg.TimestampzExp(pg.CustomExpression(statementTime, pg.Token("+"), interval))
}
