package external

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
)

const (
	reviewPageSize      = domain.MaxReviewCandidates
	maxReviewGrantPages = 16
)

type ReviewOwnerSource struct {
	topics  service.TopicChecker
	users   reviewOwnerClient
	ratings reviewOwnerClient
}

type reviewOwnerClient struct {
	base  *url.URL
	token string
	http  *http.Client
}

func NewReviewOwnerSource(topics service.TopicChecker, usersURL, usersToken, ratingsURL, ratingsToken string) (*ReviewOwnerSource, error) {
	if topics == nil {
		return nil, errors.New("separate review sources require CONTENT_ENTITIES_URL")
	}
	client := &http.Client{
		Timeout:       2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	users, usersOK := newReviewOwnerClient(usersURL, usersToken, client)
	ratings, ratingsOK := newReviewOwnerClient(ratingsURL, ratingsToken, client)
	if !usersOK || !ratingsOK || usersToken == ratingsToken {
		return nil, errors.New("separate review sources require valid Users and Ratings URLs and distinct tokens")
	}

	return &ReviewOwnerSource{
		topics:  topics,
		users:   users,
		ratings: ratings,
	}, nil
}

func newReviewOwnerClient(address, token string, client *http.Client) (reviewOwnerClient, bool) {
	base, err := url.Parse(address)
	if err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return reviewOwnerClient{}, false
	}
	if base.Scheme != schemeHTTPS && (base.Scheme != schemeHTTP || !net.ParseIP(base.Hostname()).IsLoopback()) {
		return reviewOwnerClient{}, false
	}
	if len(token) < 32 || len(token) > 256 || strings.ContainsFunc(token, func(r rune) bool { return r <= 32 || r >= 127 }) {
		return reviewOwnerClient{}, false
	}

	return reviewOwnerClient{
		base:  base,
		token: token,
		http:  client,
	}, true
}

func (c *ReviewOwnerSource) FindReviewCandidates(ctx context.Context, check domain.ReviewCheck) (domain.ReviewCandidates, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if !reviewUUID(check.TopicID) || !reviewUUID(check.ProposalAuthorID) ||
		(check.MaterialOwnerID != "" && !reviewUUID(check.MaterialOwnerID)) || len(check.AssigneeIDs) > 3 {
		return domain.ReviewCandidates{}, errReviewSource
	}
	if err := c.topics.CheckActiveTopic(ctx, check.TopicID); err != nil {
		if errors.Is(err, service.ErrInactiveTopic) {
			return domain.ReviewCandidates{}, nil
		}

		return domain.ReviewCandidates{}, errReviewSource
	}

	scores, err := c.collectReviewScores(ctx, check)
	if err != nil {
		return domain.ReviewCandidates{}, err
	}
	ranked := selectReviewCandidates(scores, check.MaterialOwnerID)
	ids := make([]string, 0, len(ranked)+len(check.AssigneeIDs))
	ids = append(ids, ranked...)
	for _, id := range check.AssigneeIDs {
		if !reviewUUID(id) || id == check.ProposalAuthorID {
			return domain.ReviewCandidates{}, errReviewSource
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	eligible, err := c.findEligibleReviewers(ctx, check.TopicID, ids)
	if err != nil {
		return domain.ReviewCandidates{}, err
	}

	return domain.ReviewCandidates{
		RankedIDs:   eligibleReviewIDs(ranked, eligible),
		EligibleIDs: eligibleReviewIDs(check.AssigneeIDs, eligible),
	}, nil
}

type reviewIDs struct {
	UserIDs []string `json:"user_ids"`
}

type reviewGrantPage struct {
	reviewIDs
	NextAfter string `json:"next_after"`
}

type reviewScore struct {
	UserID string `json:"user_id"`
	Points *int64 `json:"points"`
}

func reviewUUID(raw string) bool {
	id, err := uuid.Parse(raw)

	return err == nil && id != uuid.Nil && raw == id.String()
}

func (c *ReviewOwnerSource) collectReviewScores(ctx context.Context, check domain.ReviewCheck) ([]reviewScore, error) {
	var scores []reviewScore
	var after string
	grants := c.users.base.JoinPath("internal", "review-grants", check.TopicID)
	lookup := c.ratings.base.JoinPath("internal", "review-scores", check.TopicID, "lookup")
	for range maxReviewGrantPages {
		params := url.Values{"limit": {strconv.Itoa(reviewPageSize)}}
		if after != "" {
			params.Set("after", after)
		}
		grants.RawQuery = params.Encode()
		var page reviewGrantPage
		if err := c.users.requestReviewJSON(ctx, grants, nil, &page); err != nil || !validGrantPage(page, after) {
			return nil, errReviewSource
		}
		ids := slices.DeleteFunc(page.UserIDs, func(id string) bool { return id == check.ProposalAuthorID })
		if len(ids) > 0 {
			rows, err := c.reviewScores(ctx, lookup, check.TopicID, ids)
			if err != nil {
				return nil, err
			}
			scores = append(scores, rows...)
		}
		if page.NextAfter == "" {
			return scores, nil
		}
		after = page.NextAfter
	}

	return nil, errReviewSource
}

func validGrantPage(page reviewGrantPage, after string) bool {
	if page.UserIDs == nil || len(page.UserIDs) > reviewPageSize {
		return false
	}
	for _, id := range page.UserIDs {
		if id <= after || !reviewUUID(id) {
			return false
		}
		after = id
	}

	return page.NextAfter == "" || (len(page.UserIDs) == reviewPageSize && page.NextAfter == after)
}

func (c *ReviewOwnerSource) reviewScores(ctx context.Context, endpoint *url.URL, topic string, ids []string) ([]reviewScore, error) {
	var result struct {
		TopicID string        `json:"topic_id"`
		Scores  []reviewScore `json:"scores"`
	}
	if err := c.ratings.requestReviewJSON(ctx, endpoint, reviewIDs{ids}, &result); err != nil ||
		result.TopicID != topic || len(result.Scores) != len(ids) {
		return nil, errReviewSource
	}
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		requested[id] = true
	}
	for _, row := range result.Scores {
		if !requested[row.UserID] || row.Points == nil || *row.Points < 0 {
			return nil, errReviewSource
		}
		delete(requested, row.UserID)
	}

	return result.Scores, nil
}

func selectReviewCandidates(scores []reviewScore, owner string) []string {
	slices.SortFunc(scores, func(a, b reviewScore) int {
		if res := cmp.Compare(*b.Points, *a.Points); res != 0 {
			return res
		}

		return strings.Compare(a.UserID, b.UserID)
	})
	ranked := make([]string, 0, min(len(scores), domain.MaxReviewCandidates))
	for _, row := range scores {
		if len(ranked) < domain.MaxReviewCandidates {
			ranked = append(ranked, row.UserID)

			continue
		}
		if row.UserID == owner {
			ranked[len(ranked)-1] = owner

			break
		}
	}

	return ranked
}

func (c *ReviewOwnerSource) findEligibleReviewers(ctx context.Context, topic string, ids []string) (map[string]bool, error) {
	endpoint := c.users.base.JoinPath("internal", "review-grants", topic, "check")
	found := make(map[string]bool, len(ids))
	for batch := range slices.Chunk(ids, reviewPageSize) {
		var result reviewIDs
		if err := c.users.requestReviewJSON(ctx, endpoint, reviewIDs{batch}, &result); err != nil ||
			result.UserIDs == nil || len(result.UserIDs) > len(batch) {
			return nil, errReviewSource
		}
		for _, id := range result.UserIDs {
			if found[id] || !slices.Contains(batch, id) {
				return nil, errReviewSource
			}
			found[id] = true
		}
	}

	return found, nil
}

func eligibleReviewIDs(ids []string, found map[string]bool) []string {
	eligible := make([]string, 0, len(ids))
	for _, id := range ids {
		if found[id] {
			eligible = append(eligible, id)
		}
	}

	return eligible
}

func (c reviewOwnerClient) requestReviewJSON(ctx context.Context, endpoint *url.URL, payload, result any) error {
	method := http.MethodGet
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return errReviewSource
		}
		method, body = http.MethodPost, bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return errReviewSource
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return errReviewSource
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errReviewSource
	}
	const maxResponseBytes = 16 * 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		return errReviewSource
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(result) != nil || decoder.Decode(new(any)) != io.EOF {
		return errReviewSource
	}

	return nil
}
