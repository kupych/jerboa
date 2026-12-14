package db

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jerboa/internal/models"
)

func (q *Queries) ListVideos(ctx context.Context, bandID uuid.UUID, includeUploading bool) ([]models.Video, error) {
	statusFilter := "AND v.status = 'ready'"
	if includeUploading {
		statusFilter = ""
	}
	rows, err := q.pool.Query(ctx, `
		SELECT v.id, v.band_id, v.uploaded_by, v.title, v.description, v.source_key,
		       v.storage_prefix, v.projection, v.status, v.duration_ms, v.width, v.height,
		       v.fps, v.total_size, v.has_poster, v.set_id, v.track_id, v.recorded_at, v.created_at,
		       COALESCE(u.display_name, ''), COALESCE(u.email, ''),
		       COALESCE(s.name, ''), COALESCE(t.title, ''),
		       (SELECT COUNT(*) FROM video_comments vc WHERE vc.video_id = v.id)
		FROM videos v
		LEFT JOIN users u ON u.id = v.uploaded_by
		LEFT JOIN sets s ON s.id = v.set_id
		LEFT JOIN tracks t ON t.id = v.track_id
		WHERE v.band_id = $1 `+statusFilter+`
		ORDER BY COALESCE(v.recorded_at, v.created_at) DESC, v.created_at DESC
	`, bandID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.Video
	for rows.Next() {
		var v models.Video
		var uName, uEmail string
		if err := rows.Scan(
			&v.ID, &v.BandID, &v.UploadedBy, &v.Title, &v.Description, &v.SourceKey,
			&v.StoragePrefix, &v.Projection, &v.Status, &v.DurationMS, &v.Width, &v.Height,
			&v.FPS, &v.TotalSize, &v.HasPoster, &v.SetID, &v.TrackID, &v.RecordedAt, &v.CreatedAt,
			&uName, &uEmail, &v.SetName, &v.TrackTitle, &v.CommentCount,
		); err != nil {
			return nil, err
		}
		if v.UploadedBy != nil {
			v.Uploader = &models.User{ID: *v.UploadedBy, DisplayName: uName, Email: uEmail}
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (q *Queries) ListVideosBySet(ctx context.Context, setID uuid.UUID) ([]models.Video, error) {
	rows, err := q.pool.Query(ctx, `
		SELECT v.id, v.band_id, v.uploaded_by, v.title, v.description, v.source_key,
		       v.storage_prefix, v.projection, v.status, v.duration_ms, v.width, v.height,
		       v.fps, v.total_size, v.has_poster, v.set_id, v.track_id, v.recorded_at, v.created_at,
		       COALESCE(u.display_name, ''), COALESCE(u.email, ''),
		       (SELECT COUNT(*) FROM video_comments vc WHERE vc.video_id = v.id)
		FROM videos v
		LEFT JOIN users u ON u.id = v.uploaded_by
		WHERE v.set_id = $1 AND v.status = 'ready'
		ORDER BY COALESCE(v.recorded_at, v.created_at) ASC, v.created_at ASC
	`, setID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.Video
	for rows.Next() {
		var v models.Video
		var uName, uEmail string
		if err := rows.Scan(
			&v.ID, &v.BandID, &v.UploadedBy, &v.Title, &v.Description, &v.SourceKey,
			&v.StoragePrefix, &v.Projection, &v.Status, &v.DurationMS, &v.Width, &v.Height,
			&v.FPS, &v.TotalSize, &v.HasPoster, &v.SetID, &v.TrackID, &v.RecordedAt, &v.CreatedAt,
			&uName, &uEmail, &v.CommentCount,
		); err != nil {
			return nil, err
		}
		if v.UploadedBy != nil {
			v.Uploader = &models.User{ID: *v.UploadedBy, DisplayName: uName, Email: uEmail}
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (q *Queries) GetVideo(ctx context.Context, videoID uuid.UUID) (*models.Video, error) {
	var v models.Video
	var uName, uEmail string
	err := q.pool.QueryRow(ctx, `
		SELECT v.id, v.band_id, v.uploaded_by, v.title, v.description, v.source_key,
		       v.storage_prefix, v.projection, v.status, v.duration_ms, v.width, v.height,
		       v.fps, v.total_size, v.has_poster, v.set_id, v.track_id, v.recorded_at, v.created_at,
		       COALESCE(u.display_name, ''), COALESCE(u.email, ''),
		       COALESCE(s.name, ''), COALESCE(t.title, ''),
		       (SELECT COUNT(*) FROM video_comments vc WHERE vc.video_id = v.id)
		FROM videos v
		LEFT JOIN users u ON u.id = v.uploaded_by
		LEFT JOIN sets s ON s.id = v.set_id
		LEFT JOIN tracks t ON t.id = v.track_id
		WHERE v.id = $1
	`, videoID).Scan(
		&v.ID, &v.BandID, &v.UploadedBy, &v.Title, &v.Description, &v.SourceKey,
		&v.StoragePrefix, &v.Projection, &v.Status, &v.DurationMS, &v.Width, &v.Height,
		&v.FPS, &v.TotalSize, &v.HasPoster, &v.SetID, &v.TrackID, &v.RecordedAt, &v.CreatedAt,
		&uName, &uEmail, &v.SetName, &v.TrackTitle, &v.CommentCount,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if v.UploadedBy != nil {
		v.Uploader = &models.User{ID: *v.UploadedBy, DisplayName: uName, Email: uEmail}
	}
	return &v, nil
}

func (q *Queries) FindVideoBySourceKey(ctx context.Context, bandID uuid.UUID, sourceKey string) (*models.Video, error) {
	if sourceKey == "" {
		return nil, nil
	}
	var id uuid.UUID
	err := q.pool.QueryRow(ctx, `
		SELECT id FROM videos
		WHERE band_id = $1 AND source_key = $2
		ORDER BY (status = 'ready') DESC, created_at DESC
		LIMIT 1
	`, bandID, sourceKey).Scan(&id)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return q.GetVideo(ctx, id)
}

func (q *Queries) CreateVideo(ctx context.Context, v *models.Video) error {
	return q.pool.QueryRow(ctx, `
		INSERT INTO videos (
			id, band_id, uploaded_by, title, description, source_key,
			storage_prefix, projection, status, set_id, track_id, recorded_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING created_at
	`, v.ID, v.BandID, v.UploadedBy, v.Title, v.Description, v.SourceKey,
		v.StoragePrefix, v.Projection, v.Status, v.SetID, v.TrackID, v.RecordedAt,
	).Scan(&v.CreatedAt)
}

func (q *Queries) CompleteVideo(ctx context.Context, videoID, bandID uuid.UUID, durationMS int64, width, height int, fps float64, totalSize int64, hasPoster bool) error {
	_, err := q.pool.Exec(ctx, `
		UPDATE videos
		SET status = 'ready',
		    duration_ms = $3,
		    width = $4,
		    height = $5,
		    fps = $6,
		    total_size = $7,
		    has_poster = $8
		WHERE id = $1 AND band_id = $2
	`, videoID, bandID, durationMS, width, height, fps, totalSize, hasPoster)
	return err
}

func (q *Queries) UpdateVideoMeta(ctx context.Context, videoID, bandID uuid.UUID, title, description string, setID, trackID *uuid.UUID, recordedAt *time.Time) error {
	_, err := q.pool.Exec(ctx, `
		UPDATE videos
		SET title = $3,
		    description = $4,
		    set_id = $5,
		    track_id = $6,
		    recorded_at = $7
		WHERE id = $1 AND band_id = $2
	`, videoID, bandID, title, description, setID, trackID, recordedAt)
	return err
}

func (q *Queries) DeleteVideo(ctx context.Context, videoID, bandID uuid.UUID) (string, error) {
	var prefix string
	err := q.pool.QueryRow(ctx, `
		DELETE FROM videos
		WHERE id = $1 AND band_id = $2
		RETURNING storage_prefix
	`, videoID, bandID).Scan(&prefix)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return prefix, err
}

// --- Video Comments ---

func (q *Queries) ListVideoComments(ctx context.Context, videoID uuid.UUID) ([]models.VideoComment, error) {
	rows, err := q.pool.Query(ctx, `
		SELECT c.id, c.video_id, c.user_id, c.parent_id, c.body,
		       c.timestamp_ms, c.yaw_deg, c.pitch_deg, c.fov_deg, c.created_at, c.updated_at,
		       COALESCE(u.display_name, ''), COALESCE(u.email, ''), COALESCE(u.avatar_url, '')
		FROM video_comments c
		LEFT JOIN users u ON u.id = c.user_id
		WHERE c.video_id = $1
		ORDER BY COALESCE(c.timestamp_ms, 9223372036854775807) ASC, c.created_at ASC
	`, videoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var flat []models.VideoComment
	for rows.Next() {
		var c models.VideoComment
		var uName, uEmail, uAvatar string
		if err := rows.Scan(
			&c.ID, &c.VideoID, &c.UserID, &c.ParentID, &c.Body,
			&c.TimestampMS, &c.YawDeg, &c.PitchDeg, &c.FovDeg, &c.CreatedAt, &c.UpdatedAt,
			&uName, &uEmail, &uAvatar,
		); err != nil {
			return nil, err
		}
		if c.UserID != nil {
			c.User = &models.User{ID: *c.UserID, DisplayName: uName, Email: uEmail, AvatarURL: uAvatar}
		} else {
			c.User = &models.User{DisplayName: "deleted user"}
		}
		flat = append(flat, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Nest replies under parent comments, matching track comments.
	byID := make(map[uuid.UUID]int, len(flat))
	var roots []models.VideoComment
	for _, c := range flat {
		if c.ParentID == nil {
			byID[c.ID] = len(roots)
			roots = append(roots, c)
		}
	}
	for _, c := range flat {
		if c.ParentID != nil {
			if idx, ok := byID[*c.ParentID]; ok {
				roots[idx].Replies = append(roots[idx].Replies, c)
			} else {
				roots = append(roots, c)
			}
		}
	}
	return roots, nil
}

func (q *Queries) CreateVideoComment(ctx context.Context, c *models.VideoComment) error {
	return q.pool.QueryRow(ctx, `
		INSERT INTO video_comments (video_id, user_id, parent_id, body, timestamp_ms, yaw_deg, pitch_deg, fov_deg)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, created_at, updated_at
	`, c.VideoID, c.UserID, c.ParentID, c.Body, c.TimestampMS, c.YawDeg, c.PitchDeg, c.FovDeg,
	).Scan(&c.ID, &c.CreatedAt, &c.UpdatedAt)
}

func (q *Queries) GetVideoComment(ctx context.Context, commentID uuid.UUID) (*models.VideoComment, error) {
	var c models.VideoComment
	err := q.pool.QueryRow(ctx, `
		SELECT id, video_id, user_id, parent_id, body, timestamp_ms, yaw_deg, pitch_deg, fov_deg, created_at, updated_at
		FROM video_comments
		WHERE id = $1
	`, commentID).Scan(
		&c.ID, &c.VideoID, &c.UserID, &c.ParentID, &c.Body,
		&c.TimestampMS, &c.YawDeg, &c.PitchDeg, &c.FovDeg, &c.CreatedAt, &c.UpdatedAt,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (q *Queries) UpdateVideoComment(ctx context.Context, commentID uuid.UUID, body string) error {
	_, err := q.pool.Exec(ctx, `
		UPDATE video_comments
		SET body = $2, updated_at = now()
		WHERE id = $1
	`, commentID, body)
	return err
}

func (q *Queries) DeleteVideoComment(ctx context.Context, commentID uuid.UUID) error {
	_, err := q.pool.Exec(ctx, `DELETE FROM video_comments WHERE id = $1`, commentID)
	return err
}
