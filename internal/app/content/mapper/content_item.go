package mapper

import (
	"time"

	"github.com/overmindv/content/internal/dto"
	"github.com/overmindv/content/internal/pkg/domain"
	content "github.com/overmindv/content/pkg/api/content"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func CreateContentItemFromProto(req *content.CreateContentItemRequest, actorID string) dto.CreateContentItem {
	assets := make([]dto.CreateContentAsset, 0, len(req.GetAssets()))
	for _, asset := range req.GetAssets() {
		assets = append(assets, dto.CreateContentAsset{
			AssetID:  asset.GetAssetId(),
			Kind:     asset.GetKind(),
			Title:    asset.GetTitle(),
			Position: int(asset.GetPosition()),
		})
	}

	return dto.CreateContentItem{
		Type:        req.GetType(),
		Status:      req.GetStatus(),
		Title:       req.GetTitle(),
		Slug:        req.GetSlug(),
		Description: req.GetDescription(),
		Format:      req.GetFormat(),
		Source:      req.GetSource(),
		Message:     req.GetMessage(),
		CreatedBy:   actorID,
		Tags:        req.GetTags(),
		Assets:      assets,
		Learning:    learningFromProto(req.GetLearning()),
	}
}

func UpdateContentItemFromProto(req *content.UpdateContentItemRequest, actorID string) dto.UpdateContentItem {
	return dto.UpdateContentItem{
		ID:          req.GetId(),
		Type:        req.GetType(),
		Status:      req.GetStatus(),
		Title:       req.GetTitle(),
		Slug:        req.GetSlug(),
		Description: req.GetDescription(),
		UpdatedBy:   actorID,
		Learning:    learningFromProto(req.GetLearning()),
	}
}

func CreateContentRevisionFromProto(req *content.CreateContentRevisionRequest, actorID string) dto.CreateContentRevision {
	return dto.CreateContentRevision{
		ContentItemID:      req.GetContentItemId(),
		ExpectedRevisionID: req.GetExpectedRevisionId(),
		Format:             req.GetFormat(),
		Source:             req.GetSource(),
		Message:            req.GetMessage(),
		CreatedBy:          actorID,
	}
}

func ToCreateInput(payload dto.CreateContentItem) domain.CreateContentItemInput {
	assets := make([]domain.CreateContentAssetInput, 0, len(payload.Assets))
	for _, asset := range payload.Assets {
		assets = append(assets, domain.CreateContentAssetInput{
			AssetID:  asset.AssetID,
			Kind:     domain.AssetKind(asset.Kind),
			Title:    asset.Title,
			Position: asset.Position,
		})
	}

	return domain.CreateContentItemInput{
		Type:        domain.ContentType(payload.Type),
		Status:      domain.ContentStatus(payload.Status),
		Title:       payload.Title,
		Slug:        payload.Slug,
		Description: payload.Description,
		Format:      domain.ContentFormat(payload.Format),
		Source:      payload.Source,
		Message:     payload.Message,
		CreatedBy:   payload.CreatedBy,
		Tags:        payload.Tags,
		Assets:      assets,
		Learning:    learningToDomain(payload.Learning),
	}
}

func ToUpdateInput(payload dto.UpdateContentItem) domain.UpdateContentItemInput {
	return domain.UpdateContentItemInput{
		ID:          payload.ID,
		Type:        domain.ContentType(payload.Type),
		Status:      domain.ContentStatus(payload.Status),
		Title:       payload.Title,
		Slug:        payload.Slug,
		Description: payload.Description,
		UpdatedBy:   payload.UpdatedBy,
		Learning:    learningToDomain(payload.Learning),
	}
}

func ToCreateRevisionInput(payload dto.CreateContentRevision) domain.CreateContentRevisionInput {
	return domain.CreateContentRevisionInput{
		ContentItemID:      payload.ContentItemID,
		ExpectedRevisionID: payload.ExpectedRevisionID,
		Format:             domain.ContentFormat(payload.Format),
		Source:             payload.Source,
		Message:            payload.Message,
		CreatedBy:          payload.CreatedBy,
	}
}

func FromAttachmentSet(set *content.AttachmentSet) *domain.AttachmentSet {
	if set == nil {
		return nil
	}
	assets := make([]domain.CreateContentAssetInput, 0, len(set.GetAssets()))
	for _, asset := range set.GetAssets() {
		assets = append(assets, domain.CreateContentAssetInput{
			AssetID:  asset.GetAssetId(),
			Kind:     domain.AssetKind(asset.GetKind()),
			Title:    asset.GetTitle(),
			Position: int(asset.GetPosition()),
		})
	}

	return &domain.AttachmentSet{
		Assets: assets,
	}
}

func ToProto(item domain.ContentItem) *content.ContentItem {
	result := &content.ContentItem{
		Id:                  item.ID,
		Type:                string(item.Type),
		Status:              string(item.Status),
		Title:               item.Title,
		Slug:                item.Slug,
		Description:         item.Description,
		CurrentRevisionId:   item.CurrentRevisionID,
		PublishedRevisionId: item.PublishedRevisionID,
		CreatedBy:           item.CreatedBy,
		UpdatedBy:           item.UpdatedBy,
		CreatedAt:           timestamppb.New(item.CreatedAt),
		UpdatedAt:           timestamppb.New(item.UpdatedAt),
		PublishedAt:         timestampOrNil(item.PublishedAt),
		ArchivedAt:          timestampOrNil(item.ArchivedAt),
		Tags:                ToProtoTags(item.Tags),
		Assets:              ToProtoAssets(item.Assets),
		Learning:            ToProtoLearning(item.Learning),
	}
	if item.CurrentRevision != nil {
		result.CurrentRevision = ToProtoRevision(*item.CurrentRevision)
	}

	return result
}

func learningFromProto(value *content.ContentLearningMetadata) *dto.LearningMetadata {
	if value == nil {
		return nil
	}

	return &dto.LearningMetadata{
		TopicIDs:         value.GetTopicIds(),
		EstimatedMinutes: value.GetEstimatedMinutes(),
		LearningOutcomes: value.GetLearningOutcomes(),
	}
}

func learningToDomain(value *dto.LearningMetadata) *domain.LearningMetadata {
	if value == nil {
		return nil
	}

	return &domain.LearningMetadata{
		TopicIDs:         value.TopicIDs,
		EstimatedMinutes: value.EstimatedMinutes,
		LearningOutcomes: value.LearningOutcomes,
	}
}

func ToProtoLearning(value *domain.LearningMetadata) *content.ContentLearningMetadata {
	if value == nil {
		return nil
	}

	return &content.ContentLearningMetadata{
		TopicIds:         value.TopicIDs,
		EstimatedMinutes: value.EstimatedMinutes,
		LearningOutcomes: value.LearningOutcomes,
	}
}

func ToProtoList(items []domain.ContentItem) []*content.ContentItem {
	result := make([]*content.ContentItem, 0, len(items))
	for _, item := range items {
		result = append(result, ToProto(item))
	}

	return result
}

func ToProtoRevision(revision domain.ContentRevision) *content.ContentRevision {
	// PostgreSQL INTEGER и protobuf int32 задают одинаковый диапазон ревизии.
	revisionNumber := int32(revision.Revision) //nolint:gosec // значение получено из INTEGER

	return &content.ContentRevision{
		Id:                     revision.ID,
		ContentItemId:          revision.ContentItemID,
		Revision:               revisionNumber,
		Format:                 string(revision.Format),
		Source:                 revision.Source,
		SourceHash:             revision.SourceHash,
		Message:                revision.Message,
		CreatedBy:              revision.CreatedBy,
		CreatedAt:              timestamppb.New(revision.CreatedAt),
		RestoredFromRevisionId: revision.RestoredFromRevisionID,
	}
}

func ToProtoRevisions(revisions []domain.ContentRevision) []*content.ContentRevision {
	result := make([]*content.ContentRevision, 0, len(revisions))
	for _, revision := range revisions {
		result = append(result, ToProtoRevision(revision))
	}

	return result
}

func ToProtoTags(tags []domain.Tag) []*content.Tag {
	result := make([]*content.Tag, 0, len(tags))
	for _, tag := range tags {
		result = append(result, &content.Tag{
			Id:        tag.ID,
			Name:      tag.Name,
			Slug:      tag.Slug,
			CreatedAt: timestamppb.New(tag.CreatedAt),
		})
	}

	return result
}

func ToProtoAssets(assets []domain.ContentAsset) []*content.ContentAsset {
	result := make([]*content.ContentAsset, 0, len(assets))
	for _, asset := range assets {
		// Position приходит из protobuf int32 или PostgreSQL INTEGER.
		position := int32(asset.Position) //nolint:gosec // источники ограничены int32
		result = append(result, &content.ContentAsset{
			Id:            asset.ID,
			ContentItemId: asset.ContentItemID,
			RevisionId:    asset.RevisionID,
			AssetId:       asset.AssetID,
			Kind:          string(asset.Kind),
			Title:         asset.Title,
			Position:      position,
			CreatedAt:     timestamppb.New(asset.CreatedAt),
		})
	}

	return result
}

func timestampOrNil(value *time.Time) *timestamppb.Timestamp {
	if value == nil {
		return nil
	}

	return timestamppb.New(*value)
}
