-- 360° (and flat) rehearsal videos stored as HLS fMP4 trees in S3,
-- with timestamp + optional look-angle comments and optional links to a set or track.

CREATE TABLE videos (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    band_id        UUID NOT NULL REFERENCES bands(id) ON DELETE CASCADE,
    uploaded_by    UUID REFERENCES users(id) ON DELETE SET NULL,
    title          TEXT NOT NULL,
    description    TEXT NOT NULL DEFAULT '',
    source_key     TEXT NOT NULL DEFAULT '',
    storage_prefix TEXT NOT NULL,
    projection     TEXT NOT NULL DEFAULT 'equirect360',
    status         TEXT NOT NULL DEFAULT 'uploading',
    duration_ms    BIGINT NOT NULL DEFAULT 0,
    width          INT NOT NULL DEFAULT 0,
    height         INT NOT NULL DEFAULT 0,
    fps            DOUBLE PRECISION NOT NULL DEFAULT 0,
    total_size     BIGINT NOT NULL DEFAULT 0,
    has_poster     BOOLEAN NOT NULL DEFAULT false,
    set_id         UUID REFERENCES sets(id) ON DELETE SET NULL,
    track_id       UUID REFERENCES tracks(id) ON DELETE SET NULL,
    recorded_at    TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_videos_band_created ON videos(band_id, created_at DESC);
CREATE INDEX idx_videos_band_source_key ON videos(band_id, source_key) WHERE source_key <> '';

CREATE TABLE video_comments (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    video_id     UUID NOT NULL REFERENCES videos(id) ON DELETE CASCADE,
    user_id      UUID REFERENCES users(id) ON DELETE SET NULL,
    parent_id    UUID REFERENCES video_comments(id) ON DELETE CASCADE,
    body         TEXT NOT NULL,
    timestamp_ms BIGINT,
    yaw_deg      DOUBLE PRECISION,
    pitch_deg    DOUBLE PRECISION,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_video_comments_video ON video_comments(video_id, created_at ASC);
