DROP INDEX IF EXISTS idx_set_items_video;
ALTER TABLE set_items DROP COLUMN IF EXISTS video_id;
