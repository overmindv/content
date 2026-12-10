package content

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/overmindv/content/internal/app/content/mapper"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	contentpb "github.com/overmindv/content/pkg/api/content"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestLegacyRevisionGRPCContract(t *testing.T) {
	t.Parallel()
	private := "private-revision-source"
	large := strings.Repeat(private, service.LegacyRevisionListMaxBytes/len(private)+1)
	for _, tc := range []struct {
		name      string
		revisions []domain.ContentRevision
		err       error
		code      codes.Code
	}{
		{
			name: "repository_limit",
			err:  fmt.Errorf("%s: %w", private, service.ErrLegacyRevisionListLimit),
			code: codes.ResourceExhausted,
		},
		{
			name:      "count",
			revisions: make([]domain.ContentRevision, service.LegacyRevisionListMaxItems+1),
			code:      codes.ResourceExhausted,
		},
		{
			name: "source",
			revisions: []domain.ContentRevision{{
				Source: large,
			}},
			code: codes.ResourceExhausted,
		},
		{
			name: "hash",
			revisions: []domain.ContentRevision{{
				SourceHash: large,
			}},
			code: codes.ResourceExhausted,
		},
		{
			name: "message",
			revisions: []domain.ContentRevision{{
				Message: large,
			}},
			code: codes.ResourceExhausted,
		},
		{
			name: "not_found",
			err:  service.ErrNotFound,
			code: codes.NotFound,
		},
		{
			name: "canceled",
			err:  context.Canceled,
			code: codes.Canceled,
		},
		{
			name: "deadline",
			err:  context.DeadlineExceeded,
			code: codes.DeadlineExceeded,
		},
		{
			name: "internal",
			err:  errors.New(private),
			code: codes.Internal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, client, store := newAuthTestClient(t, testServiceToken)
			ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+testServiceToken, "x-user-id", testActor))
			store.EXPECT().ListRevisions(gomock.Any(), testOtherActor, testActor).Return(tc.revisions, tc.err)
			response, err := client.ListContentRevisions(ctx, &contentpb.ListContentRevisionsRequest{
				ContentItemId: testOtherActor,
			})
			if status.Code(err) != tc.code || response != nil {
				t.Fatal("unexpected legacy history response:", status.Code(err))
			}
			if strings.Contains(err.Error(), private) {
				t.Error("private source appeared in public error")
			}
			if tc.code == codes.ResourceExhausted && status.Convert(err).Message() != service.ErrLegacyRevisionListLimit.Error() {
				t.Error("missing explicit history limit message")
			}
		})
	}
}

func TestLegacyRevisionGRPCPreservesSmallResponse(t *testing.T) {
	t.Parallel()
	for _, revisions := range [][]domain.ContentRevision{nil, {{
		ID:                     testOtherActor,
		ContentItemID:          testOtherActor,
		Revision:               7,
		Format:                 domain.ContentFormatMarkdown,
		Source:                 "# Private history",
		SourceHash:             "fixture-hash",
		Message:                "restored revision",
		CreatedBy:              testActor,
		CreatedAt:              time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		RestoredFromRevisionID: testActor,
	}}} {
		ctx, client, store := newAuthTestClient(t, testServiceToken)
		ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+testServiceToken, "x-user-id", testActor))
		store.EXPECT().ListRevisions(gomock.Any(), testOtherActor, testActor).Return(revisions, nil)
		response, err := client.ListContentRevisions(ctx, &contentpb.ListContentRevisionsRequest{
			ContentItemId: testOtherActor,
		})
		if err != nil || !proto.Equal(response, &contentpb.ListContentRevisionsResponse{
			Revisions: mapper.ToProtoRevisions(revisions),
		}) {
			t.Fatal("small or empty history changed:", err)
		}
	}
}
