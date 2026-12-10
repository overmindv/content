//go:build component

package component

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	contentapp "github.com/overmindv/content/internal/app/content"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	"github.com/overmindv/content/internal/pkg/service/external"
	"github.com/overmindv/content/internal/pkg/store/postgres"
)

func scoreFor(t testing.TB, f mergeFixture, topic, user string) int64 {
	t.Helper()
	rows, err := f.store.LookupEditorialScores(t.Context(), topic, []string{user})
	if err != nil || len(rows) != 1 || rows[0].UserID != user {
		t.Fatal("topic score unavailable", err)
	}
	return rows[0].Points
}

func TestEditorialScoresUseAcceptedRevisionAndCompensateRollback(t *testing.T) {
	f := newMergeFixture(t, postgres.WithEditorialScores())
	base := f.item.PublishedRevisionID
	author := uuid.NewString()
	p := f.proposal(author, "# Accepted contribution", nil)
	other := f.approve(p)
	if got := scoreFor(t, f, f.topic, author); got != 0 {
		t.Fatal("unmerged contribution received points", got)
	}
	merged, err := f.merge(p)
	if err != nil {
		t.Fatal(err)
	}
	if scoreFor(t, f, f.topic, author) != 10 || scoreFor(t, f, f.topic, other) != 5 || scoreFor(t, f, f.topic, f.owner) != 5 {
		t.Fatal("accepted contribution was not scored")
	}
	if scoreFor(t, f, uuid.NewString(), author) != 0 {
		t.Fatal("another topic changed the score")
	}
	if _, err := f.merge(p); err != nil || scoreFor(t, f, f.topic, author) != 10 {
		t.Fatal("merge replay awarded twice", err)
	}
	restored, err := f.store.RestorePublishedRevision(t.Context(), domain.RestorePublishedRevisionInput{
		ContentItemID:       f.item.ID,
		ExpectedPublishedID: merged.PublishedRevisionID,
		SourceRevisionID:    base,
		ActorID:             f.owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{author, other, f.owner} {
		if scoreFor(t, f, f.topic, user) != 0 {
			t.Error("rollback kept revoked points")
		}
	}
	if _, err := f.store.RestorePublishedRevision(t.Context(), domain.RestorePublishedRevisionInput{
		ContentItemID:       f.item.ID,
		ExpectedPublishedID: merged.PublishedRevisionID,
		SourceRevisionID:    base,
		ActorID:             f.owner,
	}); !errors.Is(err, service.ErrRevisionConflict) {
		t.Error("stale rollback accepted", err)
	}
	if _, err := f.merge(p); err != nil || scoreFor(t, f, f.topic, author) != 0 {
		t.Error("stale merge revived a compensated award", err)
	}
	var credits, reversals int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM content_editorial_awards WHERE proposal_id=$1`, p.ID).Scan(&credits); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM content_editorial_compensations WHERE award_id IN
        (SELECT id FROM content_editorial_awards WHERE proposal_id=$1)`, p.ID).Scan(&reversals); err != nil || credits != 3 || reversals != 3 {
		t.Error("compensation did not preserve the journal", credits, reversals, err)
	}
	f.item.PublishedRevisionID = restored.ID
	for i := range 2 {
		next := f.proposal(author, fmt.Sprintf("# New contribution %d", i), nil)
		f.approve(next)
		accepted, err := f.merge(next)
		if err != nil {
			t.Fatal(err)
		}
		f.item.PublishedRevisionID = accepted.PublishedRevisionID
	}
	if scoreFor(t, f, f.topic, author) != 10 {
		t.Error("compensation freed a daily slot")
	}
}

func TestEditorialDailyLimitsAcrossTopicsAndConcurrentMerges(t *testing.T) {
	author, reviewer := uuid.NewString(), uuid.NewString()
	fixtures := make([]mergeFixture, 4)
	proposals := make([]domain.ChangeProposal, len(fixtures))
	for i := range fixtures {
		f := newMergeFixture(t, postgres.WithEditorialScores())
		p := f.proposal(author, "# Concurrent contribution", nil)
		if err := f.store.AssignReviewers(t.Context(), domain.ReviewAssignmentRequest{
			ProposalID:         p.ID,
			RevisionID:         p.Head.ID,
			TopicID:            f.topic,
			RankedCandidateIDs: []string{f.owner, reviewer},
		}); err != nil {
			t.Fatal(err)
		}
		for _, user := range []string{f.owner, reviewer} {
			if _, err := f.store.SubmitReviewDecision(t.Context(), domain.SubmitReviewDecisionInput{
				ReviewRevisionRef: domain.ReviewRevisionRef{
					ReviewActor: domain.ReviewActor{
						ProposalID: p.ID,
						ActorID:    user,
					},
					RevisionID: p.Head.ID,
				},
				Decision: domain.ReviewApprove,
			}); err != nil {
				t.Fatal(err)
			}
		}
		fixtures[i], proposals[i] = f, p
	}
	start, results := make(chan struct{}), make(chan error, len(fixtures))
	for i, f := range fixtures {
		go func() {
			<-start
			_, err := f.merge(proposals[i])
			results <- err
		}()
	}
	close(start)
	for range fixtures {
		if err := <-results; err != nil {
			t.Fatal("concurrent merge failed", err)
		}
	}
	var authorPoints, reviewerPoints int64
	for _, f := range fixtures {
		authorPoints += scoreFor(t, f, f.topic, author)
		reviewerPoints += scoreFor(t, f, f.topic, reviewer)
	}
	if authorPoints != 20 || reviewerPoints != 15 {
		t.Error("daily limits were not shared across topics", authorPoints, reviewerPoints)
	}
}

func TestEditorialAwardFailureRollsBackPublication(t *testing.T) {
	f := newMergeFixture(t, postgres.WithEditorialScores())
	author := uuid.NewString()
	p := f.proposal(author, "# Rollback award", nil)
	f.approve(p)
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO content_editorial_balances(topic_id,user_id,points) VALUES($1,$2,9223372036854775807)`, f.topic, author); err != nil {
		t.Fatal(err)
	}
	if _, err := f.merge(p); err == nil {
		t.Fatal("publication committed without its score")
	}
	f.checkPublication(f.item.PublishedRevisionID)
	var count int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM content_editorial_awards WHERE proposal_id=$1`, p.ID).Scan(&count); err != nil || count != 0 {
		t.Error("partial awards survived rollback", err)
	}
}

func TestEditorialHTTPSourceReadsStoredScoresAndFailsClosed(t *testing.T) {
	f := newMergeFixture(t, postgres.WithEditorialScores())
	p := f.proposal(uuid.NewString(), "# Rated contribution", nil)
	other := f.approve(p)
	if _, err := f.merge(p); err != nil {
		t.Fatal(err)
	}
	low := uuid.NewString()
	otherTopic := newMergeFixture(t, postgres.WithEditorialScores())
	otherProposal := otherTopic.proposal(low, "# Contribution in another topic", nil)
	otherTopic.approve(otherProposal)
	if _, err := otherTopic.merge(otherProposal); err != nil || scoreFor(t, otherTopic, otherTopic.topic, low) != 10 {
		t.Fatal("other-topic score fixture failed", err)
	}
	ids := []string{f.owner, other, low}
	slices.Sort(ids)
	mux := http.NewServeMux()
	contentapp.RegisterEditorialScoreLookup(mux, f.store, "fixture-editorial-score-read-token")
	mux.HandleFunc("GET /internal/review-grants/{topic}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"user_ids":[%q,%q,%q],"next_after":""}`, ids[0], ids[1], ids[2])
	})
	mux.HandleFunc("POST /internal/review-grants/{topic}/check", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"user_ids":[%q,%q,%q]}`, ids[0], ids[1], ids[2])
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	source, err := external.NewReviewOwnerSource(topicFixture(f.topic), server.URL, "fixture-users-review-grant-token-32", server.URL, "fixture-editorial-score-read-token")
	if err != nil {
		t.Fatal(err)
	}
	check := domain.ReviewCheck{
		TopicID:          f.topic,
		ProposalAuthorID: p.AuthorID,
	}
	result, err := source.FindReviewCandidates(t.Context(), check)
	if err != nil || len(result.RankedIDs) != 3 || result.RankedIDs[2] != low || result.RankedIDs[0] != min(f.owner, other) {
		t.Fatal("stored topic scores were not ranked stably", result, err)
	}
	if repeated, err := source.FindReviewCandidates(t.Context(), check); err != nil || !slices.Equal(result.RankedIDs, repeated.RankedIDs) {
		t.Error("unchanged scores produced another order", err)
	}
	server.Close()
	if _, err := source.FindReviewCandidates(t.Context(), check); err == nil {
		t.Error("unavailable score source became zero scores")
	}
}

func TestEditorialSelfReviewDoesNotAddPoints(t *testing.T) {
	f := newMergeFixture(t, postgres.WithEditorialScores())
	p := f.proposal(f.owner, "# Author contribution", nil)
	reviewers := []string{uuid.NewString(), uuid.NewString()}
	if err := f.store.AssignReviewers(t.Context(), domain.ReviewAssignmentRequest{
		ProposalID:         p.ID,
		RevisionID:         p.Head.ID,
		TopicID:            f.topic,
		RankedCandidateIDs: reviewers,
	}); err != nil {
		t.Fatal(err)
	}
	for _, user := range reviewers {
		if _, err := f.store.SubmitReviewDecision(t.Context(), domain.SubmitReviewDecisionInput{
			ReviewRevisionRef: domain.ReviewRevisionRef{
				ReviewActor: domain.ReviewActor{
					ProposalID: p.ID,
					ActorID:    user,
				},
				RevisionID: p.Head.ID,
			},
			Decision: domain.ReviewApprove,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.merge(p); err != nil || scoreFor(t, f, f.topic, f.owner) != 10 {
		t.Fatal("author received review points", err)
	}
}

func BenchmarkEditorialScoreLookup(b *testing.B) {
	pool, err := pgxpool.NewWithConfig(b.Context(), testDatabaseConfig(b))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(pool.Close)
	topic := uuid.NewString()
	if _, err := pool.Exec(b.Context(), `INSERT INTO content_editorial_balances(topic_id,user_id,points)
        SELECT $1,md5(n::text)::uuid,n%20 FROM generate_series(1,100000) n`, topic); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM content_editorial_balances WHERE topic_id=$1`, topic); err != nil {
			b.Error(err)
		}
	})
	rows, err := pool.Query(b.Context(), `SELECT user_id::text FROM content_editorial_balances WHERE topic_id=$1 ORDER BY user_id LIMIT 64`, topic)
	if err != nil {
		b.Fatal(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	store := postgres.NewContentItemStore(pool, postgres.WithEditorialScores())
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if scores, err := store.LookupEditorialScores(b.Context(), topic, ids); err != nil || len(scores) != 64 {
			b.Fatal(err)
		}
	}
}

func BenchmarkMergeWithEditorialScores(b *testing.B) {
	f := newMergeFixture(b, postgres.WithEditorialScores(), postgres.WithEditorialActivity("fixture.editorial-score-benchmark"))
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		b.StopTimer()
		p := f.proposal(uuid.NewString(), fmt.Sprintf("# Benchmark scored merge %d", i), nil)
		f.approve(p)
		b.StartTimer()
		merged, err := f.merge(p)
		if err != nil {
			b.Fatal(err)
		}
		f.item.PublishedRevisionID = merged.PublishedRevisionID
	}
}
