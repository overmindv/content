-- +goose Up
-- История начислений сохраняет ID основания после штатного удаления материала.
ALTER TABLE content_editorial_awards DROP CONSTRAINT content_editorial_awards_proposal_id_fkey;
ALTER TABLE content_editorial_awards DROP CONSTRAINT content_editorial_awards_published_revision_id_fkey;

-- +goose Down
ALTER TABLE content_editorial_awards ADD CONSTRAINT content_editorial_awards_proposal_id_fkey
    FOREIGN KEY (proposal_id) REFERENCES content_change_proposals(id) NOT VALID;
ALTER TABLE content_editorial_awards ADD CONSTRAINT content_editorial_awards_published_revision_id_fkey
    FOREIGN KEY (published_revision_id) REFERENCES content_revisions(id) NOT VALID;
