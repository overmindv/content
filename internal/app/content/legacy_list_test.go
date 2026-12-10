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

func TestLegacyListGRPCContract(t *testing.T) {
	t.Parallel()
	private := "private-fixture-source"
	large := strings.Repeat(private, service.LegacyContentListMaxBytes/len(private)+1)
	for _, tc := range []struct {
		name  string
		items []domain.ContentItem
		err   error
		code  codes.Code
	}{
		{
			name: "repository_limit",
			err:  fmt.Errorf("%s: %w", private, service.ErrLegacyContentListLimit),
			code: codes.ResourceExhausted,
		},
		{
			name:  "count",
			items: make([]domain.ContentItem, service.LegacyContentListMaxItems+1),
			code:  codes.ResourceExhausted,
		},
		{
			name: "source",
			items: []domain.ContentItem{{
				CurrentRevision: &domain.ContentRevision{
					Source: large,
				},
			}},
			code: codes.ResourceExhausted,
		},
		{
			name: "tag",
			items: []domain.ContentItem{{
				Tags: []domain.Tag{{
					Name: large,
				}},
			}},
			code: codes.ResourceExhausted,
		},
		{
			name: "asset",
			items: []domain.ContentItem{{
				Assets: []domain.ContentAsset{{
					Title: large,
				}},
			}},
			code: codes.ResourceExhausted,
		},
		{
			name: "learning",
			items: []domain.ContentItem{{
				Learning: &domain.LearningMetadata{
					LearningOutcomes: []string{large},
				},
			}},
			code: codes.ResourceExhausted,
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
			store.EXPECT().List(gomock.Any(), testActor).Return(tc.items, tc.err)
			response, err := client.ListContentItems(ctx, &contentpb.ListContentItemsRequest{})
			if status.Code(err) != tc.code || response != nil {
				t.Fatal("unexpected legacy response:", status.Code(err))
			}
			if strings.Contains(err.Error(), private) {
				t.Error("private fixture appeared in public error")
			}
			if tc.code == codes.ResourceExhausted && status.Convert(err).Message() != service.ErrLegacyContentListLimit.Error() {
				t.Error("missing explicit legacy limit message")
			}
		})
	}
}

func TestLegacyListGRPCPreservesSmallResponse(t *testing.T) {
	t.Parallel()
	ctx, client, store := newAuthTestClient(t, testServiceToken)
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+testServiceToken, "x-user-id", testActor))
	items := []domain.ContentItem{{
		ID:          testOtherActor,
		CreatedBy:   testActor,
		Title:       "title",
		Slug:        "slug",
		Description: "description",
		CreatedAt:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		CurrentRevision: &domain.ContentRevision{
			Source:   "public source",
			Format:   domain.ContentFormatMarkdown,
			Revision: 7,
		},
		Tags: []domain.Tag{{
			ID:   "tag-id",
			Name: "tag",
			Slug: "tag",
		}},
		Assets: []domain.ContentAsset{{
			AssetID:  testOtherActor,
			Kind:     domain.AssetKindAttachment,
			Position: 3,
		}},
		Learning: &domain.LearningMetadata{
			EstimatedMinutes: 5,
			TopicIDs:         []string{testOtherActor},
			LearningOutcomes: []string{"first"},
		},
	}}
	store.EXPECT().List(gomock.Any(), testActor).Return(items, nil)
	response, err := client.ListContentItems(ctx, &contentpb.ListContentItemsRequest{})
	want := &contentpb.ListContentItemsResponse{
		Items: mapper.ToProtoList(items),
	}
	if err != nil || !proto.Equal(response, want) {
		t.Fatal("small response changed:", err)
	}
}
