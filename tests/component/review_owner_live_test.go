//go:build component

package component

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	contentapp "github.com/overmindv/content/internal/app/content"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	"github.com/overmindv/content/internal/pkg/service/external"
	"github.com/overmindv/content/internal/pkg/store/postgres"
	"github.com/overmindv/content/tests/builders"
)

//nolint:paralleltest // Проверки назначений используют общую очередь component-базы.
func TestReviewAssignmentsUseLiveUsersAndStoredScores(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, testDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	topic := uuid.NewString()
	users := startReviewUsers(t, pool, topic)
	owner, author := users.register(t), users.register(t)
	reviewers := []liveReviewActor{users.register(t), users.register(t), users.register(t)}
	for _, actor := range append([]liveReviewActor{owner, author}, reviewers...) {
		users.grant(t, topic, actor.ID, true)
	}
	store := postgres.NewContentItemStore(pool, postgres.WithReviewCheckScheduling(), postgres.WithEditorialScores())
	input := builders.ContentItem()
	input.CreatedBy, input.Slug = owner.ID, "live-review-"+uuid.NewString()
	input.Learning = &domain.LearningMetadata{
		TopicIDs: []string{topic},
	}
	item, err := store.Create(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupContext, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, cleanupErr := store.Delete(cleanupContext, item.ID, owner.ID); cleanupErr != nil {
			t.Error("clean up owned material", cleanupErr)
		}
	})
	if _, publishErr := store.ChangeState(ctx, domain.ChangeContentItemStateInput{
		ID:                 item.ID,
		ExpectedRevisionID: item.CurrentRevisionID,
		ActorID:            owner.ID,
	}, domain.ContentStatusPublished); publishErr != nil {
		t.Fatal(publishErr)
	}
	ids := make([]string, len(reviewers))
	for i, actor := range reviewers {
		ids[i] = actor.ID
	}
	slices.Sort(ids)
	high := ids[len(ids)-1]
	warmup, err := store.OpenChangeProposal(ctx, domain.OpenChangeProposalInput{
		ContentItemID:  item.ID,
		BaseRevisionID: item.CurrentRevisionID,
		AuthorID:       author.ID,
		Source:         "# Previously accepted contribution",
	})
	if err != nil {
		t.Fatal(err)
	}
	if assignErr := store.AssignReviewers(ctx, domain.ReviewAssignmentRequest{
		ProposalID:         warmup.ID,
		RevisionID:         warmup.Head.ID,
		TopicID:            topic,
		RankedCandidateIDs: []string{owner.ID, high},
	}); assignErr != nil {
		t.Fatal(assignErr)
	}
	for _, reviewer := range []string{owner.ID, high} {
		if _, decisionErr := store.SubmitReviewDecision(ctx, domain.SubmitReviewDecisionInput{
			ReviewRevisionRef: domain.ReviewRevisionRef{
				ReviewActor: domain.ReviewActor{
					ProposalID: warmup.ID,
					ActorID:    reviewer,
				},
				RevisionID: warmup.Head.ID,
			},
			Decision: domain.ReviewApprove,
		}); decisionErr != nil {
			t.Fatal(decisionErr)
		}
	}
	accepted, err := store.MergeChangeProposal(ctx, domain.MergeChangeProposalInput{
		ProposalID:     warmup.ID,
		ExpectedHeadID: warmup.Head.ID,
		ActorID:        owner.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := store.OpenChangeProposal(ctx, domain.OpenChangeProposalInput{
		ContentItemID:  item.ID,
		BaseRevisionID: accepted.PublishedRevisionID,
		AuthorID:       author.ID,
		Source:         "# Live source reviewed change",
	})
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := url.Parse(users.URL)
	if err != nil {
		t.Fatal(err)
	}
	usersProxy := httptest.NewServer(httputil.NewSingleHostReverseProxy(upstream))
	defer usersProxy.Close()
	scoreMux := http.NewServeMux()
	scoreToken := "fixture-" + uuid.NewString()
	contentapp.RegisterEditorialScoreLookup(scoreMux, store, scoreToken)
	scores := httptest.NewServer(scoreMux)
	defer scores.Close()
	source, err := external.NewReviewOwnerSource(topicFixture(topic), usersProxy.URL, users.ReadToken, scores.URL, scoreToken)
	if err != nil {
		t.Fatal(err)
	}
	worker := service.NewReviewCheckWorker(store, source)
	check := func() {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			claimed, checkErr := worker.CheckNext(ctx)
			if checkErr != nil {
				t.Fatal("trusted review source failed", checkErr)
			}
			if claimed {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("scheduled review check did not run")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	status := func() domain.ReviewRevisionStatus {
		t.Helper()
		state, statusErr := store.GetReviewRevisionStatus(ctx, domain.ReviewRevisionRef{
			ReviewActor: domain.ReviewActor{
				ProposalID: proposal.ID,
				ActorID:    author.ID,
			},
		})
		if statusErr != nil {
			t.Fatal(statusErr)
		}
		for _, assigned := range state.Assignments {
			if assigned.ReviewerID == author.ID {
				t.Fatal("proposal author became a reviewer")
			}
		}

		return state
	}
	vote := func(reviewer string, decision domain.ReviewDecisionKind) error {
		_, voteErr := store.SubmitReviewDecision(ctx, domain.SubmitReviewDecisionInput{
			ReviewRevisionRef: domain.ReviewRevisionRef{
				ReviewActor: domain.ReviewActor{
					ProposalID: proposal.ID,
					ActorID:    reviewer,
				},
				RevisionID: proposal.Head.ID,
			},
			Decision: decision,
			Reason:   "Reviewed",
		})

		return voteErr
	}
	check()
	initial := status()
	if len(initial.Assignments) != 2 || initial.Assignments[0].ReviewerID != owner.ID {
		t.Fatal("eligible owner did not receive the reserved place")
	}
	peer := initial.Assignments[1].ReviewerID
	if peer != high {
		t.Fatal("stored topic score did not affect assignment")
	}
	if voteErr := vote(owner.ID, domain.ReviewApprove); voteErr != nil {
		t.Fatal(voteErr)
	}
	if voteErr := vote(peer, domain.ReviewRequestChanges); voteErr != nil {
		t.Fatal(voteErr)
	}
	if outcome, _ := status().Outcome(); outcome != domain.ReviewWaitingCandidates {
		t.Fatal("disagreement did not schedule a tiebreaker")
	}
	check()
	withThird := status()
	if len(withThird.Assignments) != 3 {
		t.Fatal("trusted source did not supply a third reviewer")
	}
	third := withThird.Assignments[2].ReviewerID
	if third == owner.ID || third == peer {
		t.Fatal("tiebreaker is not distinct")
	}
	if voteErr := vote(third, domain.ReviewApprove); voteErr != nil {
		t.Fatal(voteErr)
	}
	if outcome, _ := status().Outcome(); outcome != domain.ReviewApproved {
		t.Fatal("third decision did not resolve disagreement")
	}
	users.grant(t, topic, peer, false)
	check()
	revoked := status()
	if outcome, _ := revoked.Outcome(); outcome == domain.ReviewApproved {
		t.Fatal("revoked decision still approved the proposal")
	}
	if slices.ContainsFunc(revoked.Decisions, func(v domain.ReviewDecision) bool { return v.ReviewerID == peer }) {
		t.Fatal("revoked decision remained counted")
	}
	if _, accessErr := store.GetChangeProposal(ctx, proposal.ID, peer); !errors.Is(accessErr, service.ErrProposalNotFound) {
		t.Fatal("revoked reviewer retained proposal access", accessErr)
	}
	if voteErr := vote(peer, domain.ReviewApprove); !errors.Is(voteErr, service.ErrProposalNotFound) {
		t.Fatal("revoked reviewer could vote", voteErr)
	}
	proposal, err = store.AppendChangeProposalRevision(ctx, domain.AppendChangeProposalRevisionInput{
		ProposalID:     proposal.ID,
		ExpectedHeadID: proposal.Head.ID,
		AuthorID:       author.ID,
		Source:         "# New revision with unavailable score source",
	})
	if err != nil {
		t.Fatal(err)
	}
	scores.Close()
	if found, err := worker.CheckNext(ctx); !found || err == nil {
		t.Fatal("score-source outage did not stop assignment", err)
	}
	if len(status().Assignments) != 0 {
		t.Fatal("unavailable source produced fallback candidates")
	}
	t.Log("live Users grant/revoke -> stored Content scores -> two reviewers -> third -> revoked vote and access -> no fallback on outage")
}
