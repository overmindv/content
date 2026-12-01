package content

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/overmindv/content/internal/config"
	"github.com/overmindv/content/internal/pkg/domain"
)

type EditorialScoreReader interface {
	LookupEditorialScores(context.Context, string, []string) ([]domain.EditorialScore, error)
}

func validateEditorialScores(cfg config.Config) (bool, error) {
	scores := cfg.EditorialScores
	if scores.Mode == "" || scores.Mode == "disabled" {
		if scores.Token != "" {
			return false, errors.New("editorial scores token requires enabled mode")
		}

		return false, nil
	}
	if scores.Mode != "enabled" || len(scores.Token) < 32 || len(scores.Token) > 256 ||
		strings.ContainsFunc(scores.Token, func(char rune) bool { return char <= 32 || char >= 127 }) {
		return false, errors.New("invalid editorial scores configuration")
	}
	for _, other := range []string{cfg.GRPC.ServiceToken, cfg.GRPC.ModerationToken, cfg.GRPC.CatalogToken,
		cfg.MediaToken, cfg.ReviewCandidates.Token, cfg.ReviewCandidates.Users.Token} {
		if scores.Token == other {
			return false, errors.New("editorial score lookup requires a dedicated token")
		}
	}

	return true, nil
}

func RegisterEditorialScoreLookup(mux interface {
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
}, reader EditorialScoreReader, token string) {
	mux.HandleFunc("POST /internal/review-scores/{topic_id}/lookup", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(token) < 32 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)

			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			http.Error(w, "JSON required", http.StatusUnsupportedMediaType)

			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		var input struct {
			UserIDs []string `json:"user_ids"`
		}
		topic := r.PathValue("topic_id")
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || !domain.ValidEditorialScoreLookup(topic, input.UserIDs) {
			http.Error(w, "invalid score lookup", http.StatusBadRequest)

			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		scores, err := reader.LookupEditorialScores(ctx, topic, input.UserIDs)
		if err != nil || len(scores) != len(input.UserIDs) {
			http.Error(w, "score source unavailable", http.StatusServiceUnavailable)

			return
		}
		for index, score := range scores {
			if score.UserID != input.UserIDs[index] || score.Points < 0 {
				http.Error(w, "score source unavailable", http.StatusServiceUnavailable)

				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			TopicID string                  `json:"topic_id"`
			Scores  []domain.EditorialScore `json:"scores"`
		}{topic, scores})
	})
}
