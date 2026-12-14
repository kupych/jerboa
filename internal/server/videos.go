package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"jerboa/internal/audio"
	"jerboa/internal/db"
	"jerboa/internal/models"
	"jerboa/internal/storage"
)

type VideoHandler struct {
	queries    *db.Queries
	store      *storage.Store
	s3         *storage.S3Client
	processor  *audio.Processor
	hub        *Hub
	ffmpegPath string
}

func NewVideoHandler(queries *db.Queries, store *storage.Store, s3 *storage.S3Client, processor *audio.Processor, hub *Hub, ffmpegPath string) *VideoHandler {
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	return &VideoHandler{
		queries:    queries,
		store:      store,
		s3:         s3,
		processor:  processor,
		hub:        hub,
		ffmpegPath: ffmpegPath,
	}
}

const (
	videoUploadURLTTL = 6 * time.Hour
	videoStreamURLTTL = 30 * time.Minute
	maxPresignBatch   = 500
	maxPlaylistBytes  = 4 << 20
)

// sanitizeHLSAsset validates a relative path inside a video's HLS tree
// (e.g. "master.m3u8", "poster.jpg", "v0/playlist.m3u8", "v1/seg_00012.m4s").
func sanitizeHLSAsset(raw string) (string, bool) {
	raw = strings.TrimPrefix(raw, "/")
	if raw == "" || len(raw) > 200 || strings.Contains(raw, "\\") || strings.Contains(raw, "..") {
		return "", false
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == "/" || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	for _, r := range cleaned {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == '-' || r == '/'
		if !ok {
			return "", false
		}
	}
	return cleaned, true
}

func (h *VideoHandler) getBand(w http.ResponseWriter, r *http.Request, user *models.User) (*models.Band, string, bool) {
	slug := chi.URLParam(r, "slug")
	band, err := h.queries.GetBandBySlug(r.Context(), slug)
	if err != nil || band == nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return nil, "", false
	}
	ok, role := CheckBandAccess(h.queries, r.Context(), band.ID, user.ID, user.IsAdmin)
	if !ok {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return nil, "", false
	}
	return band, role, true
}

// List returns all ready videos for a band (or all statuses when include_uploading=1).
// GET /api/bands/{slug}/videos
func (h *VideoHandler) List(w http.ResponseWriter, r *http.Request) {
	band, _, ok := h.getBand(w, r, UserFrom(r.Context()))
	if !ok {
		return
	}
	includeUploading := r.URL.Query().Get("include_uploading") == "1"
	videos, err := h.queries.ListVideos(r.Context(), band.ID, includeUploading)
	if err != nil {
		slog.Error("videos: list", "band", band.ID, "error", err)
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	if videos == nil {
		videos = []models.Video{}
	}
	writeJSON(w, videos)
}

// Create starts a new video upload session and returns the created (or existing
// uploading) video record. If source_key matches an already-ready video, returns
// it with status=ready so jerboa-sync can skip re-uploading.
// POST /api/bands/{slug}/videos
func (h *VideoHandler) Create(w http.ResponseWriter, r *http.Request) {
	if h.s3 == nil {
		http.Error(w, `{"error":"object storage not configured"}`, http.StatusNotImplemented)
		return
	}
	user := UserFrom(r.Context())
	band, _, ok := h.getBand(w, r, user)
	if !ok {
		return
	}

	var req struct {
		Title       string     `json:"title"`
		Description string     `json:"description"`
		SourceKey   string     `json:"source_key"`
		Projection  string     `json:"projection"`
		SetID       *uuid.UUID `json:"set_id"`
		TrackID     *uuid.UUID `json:"track_id"`
		RecordedAt  *time.Time `json:"recorded_at"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	req.SourceKey = strings.TrimSpace(req.SourceKey)
	if req.Title == "" {
		http.Error(w, `{"error":"title is required"}`, http.StatusBadRequest)
		return
	}
	if req.Projection == "" {
		req.Projection = "equirect360"
	}
	if req.Projection != "equirect360" && req.Projection != "flat" {
		http.Error(w, `{"error":"invalid projection"}`, http.StatusBadRequest)
		return
	}

	if req.SourceKey != "" {
		existing, err := h.queries.FindVideoBySourceKey(r.Context(), band.ID, req.SourceKey)
		if err != nil {
			http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
			return
		}
		if existing != nil {
			writeJSON(w, existing)
			return
		}
	}

	id := uuid.New()
	uid := user.ID
	v := &models.Video{
		ID:            id,
		BandID:        band.ID,
		UploadedBy:    &uid,
		Title:         req.Title,
		Description:   req.Description,
		SourceKey:     req.SourceKey,
		StoragePrefix: path.Join("videos", band.ID.String(), id.String()),
		Projection:    req.Projection,
		Status:        "uploading",
		SetID:         req.SetID,
		TrackID:       req.TrackID,
		RecordedAt:    req.RecordedAt,
		Uploader:      &models.User{ID: user.ID, DisplayName: user.DisplayName, Email: user.Email},
	}
	if err := h.queries.CreateVideo(r.Context(), v); err != nil {
		slog.Error("videos: create", "error", err)
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(v)
}

// PresignUploadURLs returns presigned S3 PUT URLs for a batch of relative HLS paths.
// POST /api/bands/{slug}/videos/{videoID}/upload-urls  {"files": ["master.m3u8", "v0/seg_00001.m4s", ...]}
func (h *VideoHandler) PresignUploadURLs(w http.ResponseWriter, r *http.Request) {
	if h.s3 == nil {
		http.Error(w, `{"error":"object storage not configured"}`, http.StatusNotImplemented)
		return
	}
	band, _, ok := h.getBand(w, r, UserFrom(r.Context()))
	if !ok {
		return
	}
	videoID, err := uuid.Parse(chi.URLParam(r, "videoID"))
	if err != nil {
		http.Error(w, `{"error":"invalid video id"}`, http.StatusBadRequest)
		return
	}
	v, err := h.queries.GetVideo(r.Context(), videoID)
	if err != nil || v == nil || v.BandID != band.ID {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}

	var req struct {
		Files []string `json:"files"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	if len(req.Files) == 0 || len(req.Files) > maxPresignBatch {
		http.Error(w, fmt.Sprintf(`{"error":"files must have 1..%d entries"}`, maxPresignBatch), http.StatusBadRequest)
		return
	}

	urls := make(map[string]string, len(req.Files))
	for _, raw := range req.Files {
		rel, valid := sanitizeHLSAsset(raw)
		if !valid {
			http.Error(w, fmt.Sprintf(`{"error":"invalid file path: %s"}`, raw), http.StatusBadRequest)
			return
		}
		key := path.Join(v.StoragePrefix, rel)
		u, err := h.s3.PresignedPutURL(r.Context(), key, videoUploadURLTTL)
		if err != nil {
			slog.Error("videos: presign put", "key", key, "error", err)
			http.Error(w, `{"error":"could not presign upload"}`, http.StatusInternalServerError)
			return
		}
		urls[rel] = u
	}

	writeJSON(w, map[string]any{"urls": urls})
}

// Complete verifies master.m3u8 exists in S3 and marks the video ready.
// POST /api/bands/{slug}/videos/{videoID}/complete
func (h *VideoHandler) Complete(w http.ResponseWriter, r *http.Request) {
	if h.s3 == nil {
		http.Error(w, `{"error":"object storage not configured"}`, http.StatusNotImplemented)
		return
	}
	band, _, ok := h.getBand(w, r, UserFrom(r.Context()))
	if !ok {
		return
	}
	videoID, err := uuid.Parse(chi.URLParam(r, "videoID"))
	if err != nil {
		http.Error(w, `{"error":"invalid video id"}`, http.StatusBadRequest)
		return
	}
	v, err := h.queries.GetVideo(r.Context(), videoID)
	if err != nil || v == nil || v.BandID != band.ID {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}

	var req struct {
		DurationMS int64   `json:"duration_ms"`
		Width      int     `json:"width"`
		Height     int     `json:"height"`
		FPS        float64 `json:"fps"`
		TotalSize  int64   `json:"total_size"`
		HasPoster  bool    `json:"has_poster"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}

	masterKey := path.Join(v.StoragePrefix, "master.m3u8")
	if _, err := h.s3.Stat(r.Context(), masterKey); err != nil {
		http.Error(w, `{"error":"master.m3u8 not found in storage"}`, http.StatusBadRequest)
		return
	}

	if err := h.queries.CompleteVideo(r.Context(), v.ID, band.ID, req.DurationMS, req.Width, req.Height, req.FPS, req.TotalSize, req.HasPoster); err != nil {
		slog.Error("videos: complete", "id", v.ID, "error", err)
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}

	updated, err := h.queries.GetVideo(r.Context(), v.ID)
	if err != nil || updated == nil {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}

	if h.hub != nil {
		h.hub.Broadcast("band:"+band.ID.String(), WSMessage{
			Type:    "activity.update",
			Payload: map[string]string{"band_id": band.ID.String()},
		})
	}

	writeJSON(w, updated)
}

// Get returns video metadata plus linked set items (if set_id is attached).
// GET /api/bands/{slug}/videos/{videoID}
func (h *VideoHandler) Get(w http.ResponseWriter, r *http.Request) {
	band, _, ok := h.getBand(w, r, UserFrom(r.Context()))
	if !ok {
		return
	}
	videoID, err := uuid.Parse(chi.URLParam(r, "videoID"))
	if err != nil {
		http.Error(w, `{"error":"invalid video id"}`, http.StatusBadRequest)
		return
	}
	v, err := h.queries.GetVideo(r.Context(), videoID)
	if err != nil || v == nil || v.BandID != band.ID {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}

	var setItems []models.SetItem
	var setVideos []models.Video
	if v.SetID != nil {
		if items, err := h.queries.ListSetItems(r.Context(), *v.SetID); err == nil {
			setItems = items
		}
		if vids, err := h.queries.ListVideosBySet(r.Context(), *v.SetID); err == nil {
			setVideos = vids
		}
	}
	if setItems == nil {
		setItems = []models.SetItem{}
	}
	if setVideos == nil {
		setVideos = []models.Video{}
	}

	writeJSON(w, map[string]any{
		"video":      v,
		"set_items":  setItems,
		"set_videos": setVideos,
	})
}

// Update modifies title, description, linked set/track, or recorded_at.
// PATCH /api/bands/{slug}/videos/{videoID}
func (h *VideoHandler) Update(w http.ResponseWriter, r *http.Request) {
	band, _, ok := h.getBand(w, r, UserFrom(r.Context()))
	if !ok {
		return
	}
	videoID, err := uuid.Parse(chi.URLParam(r, "videoID"))
	if err != nil {
		http.Error(w, `{"error":"invalid video id"}`, http.StatusBadRequest)
		return
	}
	v, err := h.queries.GetVideo(r.Context(), videoID)
	if err != nil || v == nil || v.BandID != band.ID {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}

	var req struct {
		Title       *string    `json:"title"`
		Description *string    `json:"description"`
		SetID       *uuid.UUID `json:"set_id"`
		ClearSet    bool       `json:"clear_set"`
		TrackID     *uuid.UUID `json:"track_id"`
		ClearTrack  bool       `json:"clear_track"`
		RecordedAt  *time.Time `json:"recorded_at"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}

	title := v.Title
	if req.Title != nil {
		t := strings.TrimSpace(*req.Title)
		if t == "" {
			http.Error(w, `{"error":"title cannot be empty"}`, http.StatusBadRequest)
			return
		}
		title = t
	}
	desc := v.Description
	if req.Description != nil {
		desc = *req.Description
	}
	setID := v.SetID
	if req.ClearSet {
		setID = nil
	} else if req.SetID != nil {
		setID = req.SetID
	}
	trackID := v.TrackID
	if req.ClearTrack {
		trackID = nil
	} else if req.TrackID != nil {
		trackID = req.TrackID
	}
	recAt := v.RecordedAt
	if req.RecordedAt != nil {
		recAt = req.RecordedAt
	}

	if err := h.queries.UpdateVideoMeta(r.Context(), v.ID, band.ID, title, desc, setID, trackID, recAt); err != nil {
		slog.Error("videos: update", "id", v.ID, "error", err)
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}

	updated, err := h.queries.GetVideo(r.Context(), v.ID)
	if err != nil || updated == nil {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, updated)
}

// Delete removes the video row and cleans up all HLS objects under its S3 prefix.
// DELETE /api/bands/{slug}/videos/{videoID}
func (h *VideoHandler) Delete(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	band, role, ok := h.getBand(w, r, user)
	if !ok {
		return
	}
	videoID, err := uuid.Parse(chi.URLParam(r, "videoID"))
	if err != nil {
		http.Error(w, `{"error":"invalid video id"}`, http.StatusBadRequest)
		return
	}
	v, err := h.queries.GetVideo(r.Context(), videoID)
	if err != nil || v == nil || v.BandID != band.ID {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	isUploader := v.UploadedBy != nil && *v.UploadedBy == user.ID
	if !isUploader && role != "admin" && !user.IsAdmin {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}

	prefix, err := h.queries.DeleteVideo(r.Context(), v.ID, band.ID)
	if err != nil {
		slog.Error("videos: delete", "id", v.ID, "error", err)
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	if prefix != "" && h.s3 != nil {
		if _, err := h.s3.DeletePrefix(r.Context(), strings.TrimSuffix(prefix, "/")+"/"); err != nil {
			slog.Warn("videos: delete s3 prefix", "prefix", prefix, "error", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// ServeHLS serves tiny .m3u8 playlists through Jerboa (so relative segment URLs
// stay authenticated) and 302-redirects media segments & poster images straight
// to short-lived S3 presigned URLs so zero video bytes transit the VPS.
// GET /api/bands/{slug}/videos/{videoID}/hls/*
func (h *VideoHandler) ServeHLS(w http.ResponseWriter, r *http.Request) {
	if h.s3 == nil {
		http.Error(w, `{"error":"object storage not configured"}`, http.StatusNotImplemented)
		return
	}
	band, _, ok := h.getBand(w, r, UserFrom(r.Context()))
	if !ok {
		return
	}
	videoID, err := uuid.Parse(chi.URLParam(r, "videoID"))
	if err != nil {
		http.Error(w, `{"error":"invalid video id"}`, http.StatusBadRequest)
		return
	}
	v, err := h.queries.GetVideo(r.Context(), videoID)
	if err != nil || v == nil || v.BandID != band.ID {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}

	rel, valid := sanitizeHLSAsset(chi.URLParam(r, "*"))
	if !valid {
		http.Error(w, `{"error":"invalid asset path"}`, http.StatusBadRequest)
		return
	}
	key := path.Join(v.StoragePrefix, rel)

	if strings.HasSuffix(rel, ".m3u8") {
		rc, err := h.s3.Get(r.Context(), key)
		if err != nil {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		defer rc.Close()

		data, err := io.ReadAll(io.LimitReader(rc, maxPlaylistBytes))
		if err != nil {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "private, max-age=60")
		w.WriteHeader(http.StatusOK)
		w.Write(data)
		return
	}

	u, err := h.s3.PresignedURL(r.Context(), key, videoStreamURLTTL)
	if err != nil {
		slog.Error("videos: presign get", "key", key, "error", err)
		http.Error(w, `{"error":"could not presign stream"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=300")
	http.Redirect(w, r, u, http.StatusFound)
}

// --- Video Comments ---

func (h *VideoHandler) verifyVideoAccess(r *http.Request, videoID uuid.UUID) (*models.Video, error) {
	user := UserFrom(r.Context())
	v, err := h.queries.GetVideo(r.Context(), videoID)
	if err != nil || v == nil {
		return nil, fmt.Errorf("not found")
	}
	ok, _ := CheckBandAccess(h.queries, r.Context(), v.BandID, user.ID, user.IsAdmin)
	if !ok {
		return nil, fmt.Errorf("forbidden")
	}
	return v, nil
}

// ListComments returns timestamped comments for a video.
// GET /api/videos/{videoID}/comments
func (h *VideoHandler) ListComments(w http.ResponseWriter, r *http.Request) {
	videoID, err := uuid.Parse(chi.URLParam(r, "videoID"))
	if err != nil {
		http.Error(w, `{"error":"invalid video id"}`, http.StatusBadRequest)
		return
	}
	if _, err := h.verifyVideoAccess(r, videoID); err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	comments, err := h.queries.ListVideoComments(r.Context(), videoID)
	if err != nil {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	if comments == nil {
		comments = []models.VideoComment{}
	}
	writeJSON(w, comments)
}

// CreateComment adds a timestamped (and optionally view-angle-pinned) comment.
// POST /api/videos/{videoID}/comments
func (h *VideoHandler) CreateComment(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	videoID, err := uuid.Parse(chi.URLParam(r, "videoID"))
	if err != nil {
		http.Error(w, `{"error":"invalid video id"}`, http.StatusBadRequest)
		return
	}
	v, err := h.verifyVideoAccess(r, videoID)
	if err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}

	var req struct {
		Body        string     `json:"body"`
		TimestampMS *float64   `json:"timestamp_ms"`
		YawDeg      *float64   `json:"yaw_deg"`
		PitchDeg    *float64   `json:"pitch_deg"`
		FovDeg      *float64   `json:"fov_deg"`
		ParentID    *uuid.UUID `json:"parent_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Body) == "" {
		http.Error(w, `{"error":"body is required"}`, http.StatusBadRequest)
		return
	}

	var tsMS *int64
	if req.TimestampMS != nil {
		ms := int64(*req.TimestampMS)
		tsMS = &ms
	}
	uid := user.ID
	c := &models.VideoComment{
		VideoID:     videoID,
		UserID:      &uid,
		ParentID:    req.ParentID,
		Body:        strings.TrimSpace(req.Body),
		TimestampMS: tsMS,
		YawDeg:      req.YawDeg,
		PitchDeg:    req.PitchDeg,
		FovDeg:      req.FovDeg,
	}
	if err := h.queries.CreateVideoComment(r.Context(), c); err != nil {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	c.User = user

	if h.hub != nil {
		h.hub.Broadcast("video:"+videoID.String(), WSMessage{
			Type:    "video_comment.new",
			Payload: c,
		})
		h.hub.Broadcast("band:"+v.BandID.String(), WSMessage{
			Type:    "activity.update",
			Payload: map[string]string{"band_id": v.BandID.String()},
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(c)
}

// UpdateComment edits a video comment's body (author only).
// PUT /api/video-comments/{commentID}
func (h *VideoHandler) UpdateComment(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	commentID, err := uuid.Parse(chi.URLParam(r, "commentID"))
	if err != nil {
		http.Error(w, `{"error":"invalid comment id"}`, http.StatusBadRequest)
		return
	}
	c, err := h.queries.GetVideoComment(r.Context(), commentID)
	if err != nil || c == nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	if c.UserID == nil || (*c.UserID != user.ID && !user.IsAdmin) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}
	var req struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Body) == "" {
		http.Error(w, `{"error":"body is required"}`, http.StatusBadRequest)
		return
	}
	if err := h.queries.UpdateVideoComment(r.Context(), commentID, strings.TrimSpace(req.Body)); err != nil {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	c.Body = strings.TrimSpace(req.Body)
	writeJSON(w, c)
}

// DeleteComment deletes a video comment (author or band admin).
// DELETE /api/video-comments/{commentID}
func (h *VideoHandler) DeleteComment(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	commentID, err := uuid.Parse(chi.URLParam(r, "commentID"))
	if err != nil {
		http.Error(w, `{"error":"invalid comment id"}`, http.StatusBadRequest)
		return
	}
	c, err := h.queries.GetVideoComment(r.Context(), commentID)
	if err != nil || c == nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	v, err := h.verifyVideoAccess(r, c.VideoID)
	if err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	_, role := CheckBandAccess(h.queries, r.Context(), v.BandID, user.ID, user.IsAdmin)
	isAuthor := c.UserID != nil && *c.UserID == user.ID
	if !isAuthor && role != "admin" && !user.IsAdmin {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}
	if err := h.queries.DeleteVideoComment(r.Context(), commentID); err != nil {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
