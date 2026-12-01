-- +goose Up
CREATE TABLE content_editorial_awards (
    id UUID PRIMARY KEY,
    event_id UUID NOT NULL UNIQUE,
    proposal_id UUID NOT NULL REFERENCES content_change_proposals(id),
    proposal_revision_id UUID NOT NULL,
    published_revision_id UUID NOT NULL REFERENCES content_revisions(id),
    topic_id UUID NOT NULL,
    user_id UUID NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('contribution', 'review')),
    policy_version TEXT NOT NULL CHECK (policy_version = 'v1'),
    occurred_at TIMESTAMPTZ NOT NULL,
    award_day DATE NOT NULL,
    points SMALLINT NOT NULL CHECK (points IN (0, 5, 10)),
    reason TEXT NOT NULL CHECK (reason IN ('awarded', 'daily_limit')),
    UNIQUE (proposal_id, user_id, kind),
    CHECK ((points = 0 AND reason = 'daily_limit') OR
           (reason = 'awarded' AND ((kind = 'contribution' AND points = 10) OR (kind = 'review' AND points = 5))))
);
CREATE INDEX content_editorial_awards_revision ON content_editorial_awards (published_revision_id, user_id, kind);

CREATE TABLE content_editorial_daily_usage (
    user_id UUID NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('contribution', 'review')),
    award_day DATE NOT NULL,
    used SMALLINT NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, kind, award_day),
    CHECK (used >= 0 AND used <= CASE kind WHEN 'contribution' THEN 2 ELSE 3 END)
);

CREATE TABLE content_editorial_compensations (
    award_id UUID PRIMARY KEY REFERENCES content_editorial_awards(id),
    event_id UUID NOT NULL UNIQUE,
    reason TEXT NOT NULL CHECK (reason = 'publication_rolled_back'),
    occurred_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE content_editorial_balances (
    topic_id UUID NOT NULL,
    user_id UUID NOT NULL,
    points BIGINT NOT NULL DEFAULT 0 CHECK (points >= 0),
    PRIMARY KEY (topic_id, user_id)
);

-- +goose Down
DROP TABLE content_editorial_balances;
DROP TABLE content_editorial_compensations;
DROP TABLE content_editorial_daily_usage;
DROP TABLE content_editorial_awards;
