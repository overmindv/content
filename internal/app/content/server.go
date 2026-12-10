package content

import (
	"context"

	"github.com/overmindv/content/internal/app/content/mapper"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	contentpb "github.com/overmindv/content/pkg/api/content"
	"google.golang.org/protobuf/proto"
)

type Server struct {
	contentpb.UnimplementedContentServiceServer
	itemService *service.ContentItemService
	proposals   *service.ChangeProposalService
	review      *service.ChangeReviewService
}

func (s *Server) PublishContentItem(ctx context.Context, req *contentpb.PublishContentItemRequest) (*contentpb.PublishContentItemResponse, error) {
	actor, err := actorID(ctx)
	if err != nil {
		return nil, err
	}
	item, err := s.itemService.Publish(ctx, domain.ChangeContentItemStateInput{
		ID:                 req.GetId(),
		ExpectedRevisionID: req.GetExpectedRevisionId(),
		ActorID:            actor,
	})
	if err != nil {
		return nil, toStatusError(err)
	}

	return &contentpb.PublishContentItemResponse{
		Item: mapper.ToProto(item),
	}, nil
}

func (s *Server) ArchiveContentItem(ctx context.Context, req *contentpb.ArchiveContentItemRequest) (*contentpb.ArchiveContentItemResponse, error) {
	actor, err := actorID(ctx)
	if err != nil {
		return nil, err
	}
	item, err := s.itemService.Archive(ctx, domain.ChangeContentItemStateInput{
		ID:                 req.GetId(),
		ExpectedRevisionID: req.GetExpectedRevisionId(),
		ActorID:            actor,
	})
	if err != nil {
		return nil, toStatusError(err)
	}

	return &contentpb.ArchiveContentItemResponse{
		Item: mapper.ToProto(item),
	}, nil
}

func NewServer(itemService *service.ContentItemService, proposals *service.ChangeProposalService, review *service.ChangeReviewService) *Server {
	return &Server{
		itemService: itemService,
		proposals:   proposals,
		review:      review,
	}
}

func (s *Server) CreateContentItem(ctx context.Context, req *contentpb.CreateContentItemRequest) (*contentpb.CreateContentItemResponse, error) {
	id, err := actorID(ctx)
	if err != nil {
		return nil, err
	}
	item, err := s.itemService.Create(ctx, mapper.ToCreateInput(mapper.CreateContentItemFromProto(req, id)))
	if err != nil {
		return nil, toStatusError(err)
	}

	return &contentpb.CreateContentItemResponse{
		Item: mapper.ToProto(item),
	}, nil
}

func (s *Server) GetContentItem(ctx context.Context, req *contentpb.GetContentItemRequest) (*contentpb.GetContentItemResponse, error) {
	actor, err := actorID(ctx)
	if err != nil {
		return nil, err
	}
	item, err := s.itemService.Get(ctx, req.GetId(), actor)
	if err != nil {
		return nil, toStatusError(err)
	}

	return &contentpb.GetContentItemResponse{
		Item: mapper.ToProto(item),
	}, nil
}

func (s *Server) ListContentItems(ctx context.Context, _ *contentpb.ListContentItemsRequest) (*contentpb.ListContentItemsResponse, error) {
	actor, err := actorID(ctx)
	if err != nil {
		return nil, err
	}
	items, err := s.itemService.List(ctx, actor)
	if err != nil {
		return nil, toStatusError(err)
	}

	if len(items) > service.LegacyContentListMaxItems {
		return nil, toStatusError(service.ErrLegacyContentListLimit)
	}
	response := &contentpb.ListContentItemsResponse{
		Items: mapper.ToProtoList(items),
	}
	if proto.Size(response) > service.LegacyContentListMaxBytes {
		return nil, toStatusError(service.ErrLegacyContentListLimit)
	}

	return response, nil
}

func (s *Server) GetPublishedContentItem(ctx context.Context, req *contentpb.GetPublishedContentItemRequest) (*contentpb.GetPublishedContentItemResponse, error) {
	if _, err := actorID(ctx); err != nil {
		return nil, err
	}
	item, err := s.itemService.GetPublished(ctx, req.GetId())
	if err != nil {
		return nil, toStatusError(err)
	}

	return &contentpb.GetPublishedContentItemResponse{
		Item: mapper.ToProto(item),
	}, nil
}

func (s *Server) UpdateContentItem(ctx context.Context, req *contentpb.UpdateContentItemRequest) (*contentpb.UpdateContentItemResponse, error) {
	id, err := actorID(ctx)
	if err != nil {
		return nil, err
	}
	item, err := s.itemService.Update(ctx, mapper.ToUpdateInput(mapper.UpdateContentItemFromProto(req, id)))
	if err != nil {
		return nil, toStatusError(err)
	}

	return &contentpb.UpdateContentItemResponse{
		Item: mapper.ToProto(item),
	}, nil
}

func (s *Server) DeleteContentItem(ctx context.Context, req *contentpb.DeleteContentItemRequest) (*contentpb.DeleteContentItemResponse, error) {
	actor, err := actorID(ctx)
	if err != nil {
		return nil, err
	}
	item, err := s.itemService.Delete(ctx, req.GetId(), actor)
	if err != nil {
		return nil, toStatusError(err)
	}

	return &contentpb.DeleteContentItemResponse{
		Item: mapper.ToProto(item),
	}, nil
}

func (s *Server) CreateContentRevision(ctx context.Context, req *contentpb.CreateContentRevisionRequest) (*contentpb.CreateContentRevisionResponse, error) {
	revision, err := s.createRevision(ctx, req, nil)
	if err != nil {
		return nil, err
	}

	return &contentpb.CreateContentRevisionResponse{
		Revision: revision,
	}, nil
}

func (s *Server) SaveContentDraft(ctx context.Context, req *contentpb.SaveContentDraftRequest) (*contentpb.SaveContentDraftResponse, error) {
	revision, err := s.createRevision(ctx, req.GetRevision(), &domain.DraftMetadata{
		Title:    req.GetDraftMetadata().GetTitle(),
		TopicIDs: req.GetDraftMetadata().GetTopicIds(),
	})
	if err != nil {
		return nil, err
	}

	return &contentpb.SaveContentDraftResponse{
		Revision: revision,
	}, nil
}

func (s *Server) createRevision(ctx context.Context, req *contentpb.CreateContentRevisionRequest, draft *domain.DraftMetadata) (*contentpb.ContentRevision, error) {
	id, err := actorID(ctx)
	if err != nil {
		return nil, err
	}
	input := mapper.ToCreateRevisionInput(mapper.CreateContentRevisionFromProto(req, id))
	input.Attachments = mapper.FromAttachmentSet(req.GetAttachments())
	input.DraftMetadata = draft
	revision, err := s.itemService.CreateRevision(ctx, input)
	if err != nil {
		return nil, toStatusError(err)
	}

	return mapper.ToProtoRevision(revision), nil
}

func (s *Server) ListContentRevisions(ctx context.Context, req *contentpb.ListContentRevisionsRequest) (*contentpb.ListContentRevisionsResponse, error) {
	actor, err := actorID(ctx)
	if err != nil {
		return nil, err
	}
	revisions, err := s.itemService.ListRevisions(ctx, req.GetContentItemId(), actor)
	if err != nil {
		return nil, toStatusError(err)
	}

	if len(revisions) > service.LegacyRevisionListMaxItems {
		return nil, toStatusError(service.ErrLegacyRevisionListLimit)
	}
	response := &contentpb.ListContentRevisionsResponse{
		Revisions: mapper.ToProtoRevisions(revisions),
	}
	if proto.Size(response) > service.LegacyRevisionListMaxBytes {
		return nil, toStatusError(service.ErrLegacyRevisionListLimit)
	}

	return response, nil
}
