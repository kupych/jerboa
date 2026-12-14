ALTER TABLE set_items ADD COLUMN IF NOT EXISTS video_id UUID REFERENCES videos(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS idx_set_items_video ON set_items(video_id) WHERE video_id IS NOT NULL;
