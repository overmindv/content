package content

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/overmindv/content/internal/config"
	"github.com/overmindv/content/internal/pkg/domain"
)

type scoreReaderFunc func(context.Context, string, []string) ([]domain.EditorialScore, error)

func (fn scoreReaderFunc) LookupEditorialScores(ctx context.Context, topic string, ids []string) ([]domain.EditorialScore, error) {
	return fn(ctx, topic, ids)
}

const scoreReadToken = "fixture-editorial-score-read-token"

func TestEditorialLookupRejectsUntrustedOrUnboundedRequests(t *testing.T) {
	t.Parallel()
	topic, user := uuid.NewString(), uuid.NewString()
	body := `{"user_ids":["` + user + `"]}`
	for _, sample := range []struct {
		name  string
		auth  string
		topic string
		body  string
		want  int
	}{
		{"missing token", "", topic, body, http.StatusUnauthorized},
		{"wrong token", "Bearer other-service-token", topic, body, http.StatusUnauthorized},
		{"invalid topic", "Bearer " + scoreReadToken, "not-a-uuid", body, http.StatusBadRequest},
		{"unknown field", "Bearer " + scoreReadToken, topic, `{"user_ids":["` + user + `"],"points":900}`, http.StatusBadRequest},
		{"duplicate", "Bearer " + scoreReadToken, topic, `{"user_ids":["` + user + `","` + user + `"]}`, http.StatusBadRequest},
		{"too many", "Bearer " + scoreReadToken, topic, `{"user_ids":["` + strings.Repeat(user+`","`, 64) + user + `"]}`, http.StatusBadRequest},
		{"oversized", "Bearer " + scoreReadToken, topic, body + strings.Repeat(" ", 8192), http.StatusBadRequest},
		{"trailing json", "Bearer " + scoreReadToken, topic, body + `{}`, http.StatusBadRequest},
	} {
		t.Run(sample.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			RegisterEditorialScoreLookup(mux, scoreReaderFunc(func(context.Context, string, []string) ([]domain.EditorialScore, error) {
				t.Error("invalid request reached the database")

				return nil, nil
			}), scoreReadToken)
			request := httptest.NewRequest(http.MethodPost, "/internal/review-scores/"+sample.topic+"/lookup", strings.NewReader(sample.body))
			request.Header.Set("Authorization", sample.auth)
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != sample.want {
				t.Error("unexpected status", response.Code)
			}
		})
	}
}

func TestEditorialLookupDoesNotReplaceFailuresWithZero(t *testing.T) {
	t.Parallel()
	for _, sample := range []struct {
		name string
		rows []domain.EditorialScore
		err  error
	}{
		{"database error", nil, errors.New("private SQL connection detail")},
		{"partial result", []domain.EditorialScore{}, nil},
		{"foreign result", []domain.EditorialScore{{
			UserID: uuid.NewString(),
			Points: 10,
		}}, nil},
	} {
		t.Run(sample.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			RegisterEditorialScoreLookup(mux, scoreReaderFunc(func(context.Context, string, []string) ([]domain.EditorialScore, error) {
				return sample.rows, sample.err
			}), scoreReadToken)
			request := httptest.NewRequest(http.MethodPost, "/internal/review-scores/"+uuid.NewString()+"/lookup",
				strings.NewReader(`{"user_ids":["`+uuid.NewString()+`"]}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+scoreReadToken)
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "private") {
				t.Error("failure was exposed or replaced by zero scores")
			}
		})
	}
}

func TestEditorialScoreConfigurationRequiresSeparateToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		mode         string
		token        string
		serviceToken string
		wantEnabled  bool
	}{
		{name: "unknown mode", mode: "enabeld", token: scoreReadToken},
		{name: "missing token", mode: "enabled"},
		{name: "token with disabled mode", mode: "disabled", token: scoreReadToken},
		{
			name:         "shared token",
			mode:         "enabled",
			token:        scoreReadToken,
			serviceToken: scoreReadToken,
		},
		{name: "separate token", mode: "enabled", token: scoreReadToken, wantEnabled: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			enabled, err := validateEditorialScores(config.Config{
				EditorialScores: config.EditorialScoresConfig{
					Mode:  tt.mode,
					Token: tt.token,
				},
				GRPC: config.GRPCConfig{
					ServiceToken: tt.serviceToken,
				},
			})
			if tt.wantEnabled && (err != nil || !enabled) || !tt.wantEnabled && err == nil {
				t.Errorf("validateEditorialScores() = %t, %v; want enabled = %t", enabled, err, tt.wantEnabled)
			}
		})
	}
}
