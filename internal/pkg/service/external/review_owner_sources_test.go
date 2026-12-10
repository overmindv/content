package external

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/overmindv/content/internal/pkg/domain"
)

const ownerFixtureLimit = 70

var (
	ownerUsersToken   = strings.Repeat("u", 32)
	ownerRatingsToken = strings.Repeat("r", 32)
)

func reviewFixtureID(id int) string {
	return fmt.Sprintf("bfa895fa-1100-431a-876c-%012d", id)
}

func ownerSourceFixture(t testing.TB, total int, failScores bool) (*ReviewOwnerSource, domain.ReviewCheck, *atomic.Int32) {
	t.Helper()
	check := domain.ReviewCheck{
		TopicID:          reviewFixtureID(9000),
		ProposalAuthorID: reviewFixtureID(1),
		MaterialOwnerID:  reviewFixtureID(total),
		AssigneeIDs:      []string{reviewFixtureID(2), reviewFixtureID(3), reviewFixtureID(total - 1)},
	}
	ids := make([]string, total)
	for i := range ids {
		ids[i] = reviewFixtureID(i + 1)
	}
	var checks atomic.Int32
	paths := http.NewServeMux()
	paths.HandleFunc("GET /v1/topics/"+check.TopicID, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("topic request included credentials")
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": check.TopicID, "status": "active"})
	})
	grants := "/internal/review-grants/" + check.TopicID
	paths.HandleFunc("GET "+grants, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+ownerUsersToken || r.URL.Query().Get("limit") != strconv.Itoa(reviewPageSize) {
			t.Error("unexpected request to Users")
		}
		page := ids
		if after := r.URL.Query().Get("after"); after != "" {
			i, ok := slices.BinarySearch(ids, after)
			if !ok {
				t.Error("unexpected cursor")
			}
			page = ids[i+1:]
		}
		result := reviewGrantPage{
			reviewIDs: reviewIDs{
				UserIDs: page,
			},
		}
		if len(page) > reviewPageSize {
			result.UserIDs = page[:reviewPageSize]
			result.NextAfter = page[reviewPageSize-1]
		}
		_ = json.NewEncoder(w).Encode(result)
	})
	paths.HandleFunc("POST "+grants+"/check", func(w http.ResponseWriter, r *http.Request) {
		checks.Add(1)
		input := ownerFixtureIDs(t, r, ownerUsersToken)
		input.UserIDs = slices.DeleteFunc(input.UserIDs, func(id string) bool { return id == check.AssigneeIDs[0] })
		_ = json.NewEncoder(w).Encode(input)
	})
	paths.HandleFunc("POST /internal/review-scores/"+check.TopicID+"/lookup", func(w http.ResponseWriter, r *http.Request) {
		input := ownerFixtureIDs(t, r, ownerRatingsToken)
		rows := make([]reviewScore, 0, len(input.UserIDs))
		for _, id := range input.UserIDs {
			pos, known := slices.BinarySearch(ids, id)
			if !known || id == check.ProposalAuthorID {
				t.Error("score request included an unqualified user")
			}
			var points int64 = 10
			switch {
			case pos == 64 || pos == 65:
				points = 15
			case pos >= 66:
				points = 0
			}
			rows = append(rows, reviewScore{
				UserID: id,
				Points: &points,
			})
		}
		slices.Reverse(rows)
		if failScores {
			rows = rows[1:]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"topic_id": check.TopicID, "scores": rows})
	})
	server := httptest.NewServer(paths)
	t.Cleanup(server.Close)
	topics, err := NewTopicClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	source, err := NewReviewOwnerSource(topics, server.URL, ownerUsersToken, server.URL, ownerRatingsToken)
	if err != nil {
		t.Fatal(err)
	}

	return source, check, &checks
}

func ownerFixtureIDs(t testing.TB, r *http.Request, token string) reviewIDs {
	t.Helper()
	var input reviewIDs
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.UserIDs) == 0 ||
		len(input.UserIDs) > reviewPageSize || r.Header.Get("Authorization") != "Bearer "+token {
		t.Error("invalid candidate batch request")
	}

	return input
}

func TestReviewOwnerSourceRanksAcrossPagesAndRechecks(t *testing.T) {
	t.Parallel()

	source, check, checks := ownerSourceFixture(t, ownerFixtureLimit, false)
	got, err := source.FindReviewCandidates(t.Context(), check)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.RankedIDs) != domain.MaxReviewCandidates-1 ||
		!slices.Equal(got.RankedIDs[:3], []string{reviewFixtureID(65), reviewFixtureID(66), reviewFixtureID(3)}) ||
		got.RankedIDs[len(got.RankedIDs)-1] != check.MaterialOwnerID ||
		!slices.Equal(got.EligibleIDs, check.AssigneeIDs[1:]) || checks.Load() != 2 {
		t.Error("ranking, tie-break, material owner or final eligibility is incorrect")
	}
}

func TestReviewOwnerSourceRejectsIncompleteResults(t *testing.T) {
	t.Parallel()

	source, check, checks := ownerSourceFixture(t, ownerFixtureLimit, true)
	got, err := source.FindReviewCandidates(t.Context(), check)
	if err == nil || len(got.RankedIDs) != 0 || len(got.EligibleIDs) != 0 || checks.Load() != 0 {
		t.Error("incomplete score batch yielded an assignment")
	}
}

func TestReviewOwnerSourceRejectsPartialGrantScan(t *testing.T) {
	t.Parallel()

	source, check, checks := ownerSourceFixture(t, maxReviewGrantPages*reviewPageSize+1, false)
	got, err := source.FindReviewCandidates(t.Context(), check)
	if err == nil || len(got.RankedIDs) != 0 || checks.Load() != 0 {
		t.Error("partial scan yielded an assignment")
	}
}

func TestReviewOwnerSourceRejectsRemotePlaintextAndTokenReuse(t *testing.T) {
	t.Parallel()

	topics, err := NewTopicClient("https://topics.example.test")
	if err != nil {
		t.Fatal(err)
	}
	for _, example := range []struct {
		users string
		token string
	}{
		{"http://users.example.test", ownerUsersToken},
		{"https://users.example.test", ownerRatingsToken},
	} {
		if _, err := NewReviewOwnerSource(topics, example.users, example.token, "https://ratings.example.test", ownerRatingsToken); err == nil {
			t.Error("unsafe source configuration accepted")
		}
	}
}

func BenchmarkReviewOwnerSource(b *testing.B) {
	for _, total := range []int{ownerFixtureLimit, maxReviewGrantPages * reviewPageSize} {
		b.Run(strconv.Itoa(total), func(b *testing.B) {
			source, check, _ := ownerSourceFixture(b, total, false)
			b.ReportAllocs()
			for b.Loop() {
				got, err := source.FindReviewCandidates(b.Context(), check)
				if err != nil || len(got.RankedIDs) != domain.MaxReviewCandidates-1 {
					b.Fatal("could not rank the candidate fixture", err)
				}
			}
		})
	}
}
