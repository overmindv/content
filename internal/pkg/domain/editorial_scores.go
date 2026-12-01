package domain

import (
	"errors"

	"github.com/google/uuid"
)

var ErrEditorialScoresUnavailable = errors.New("editorial scores unavailable")
var ErrEditorialScoreLookup = errors.New("invalid editorial score lookup")

type EditorialScore struct {
	UserID string `json:"user_id"`
	Points int64  `json:"points"`
}

func ValidEditorialScoreLookup(topic string, ids []string) bool {
	validID := func(raw string) bool {
		id, err := uuid.Parse(raw)

		return err == nil && id != uuid.Nil && raw == id.String()
	}
	if !validID(topic) || len(ids) == 0 || len(ids) > MaxReviewCandidates {
		return false
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !validID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}

	return true
}
