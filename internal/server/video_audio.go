package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"jerboa/internal/models"
)

// ExtractAudio creates a standard Jerboa audio Track from a 360° video's audio
// stream so members can listen audio-only (Car Mode, background mobile playback,
// waveform scrubbing, downloads). Uses audio.m4a in S3 if present, otherwise
// stream-copies AAC directly out of the video's HLS fMP4 segments.
// POST /api/bands/{slug}/videos/{videoID}/extract-audio
func (h *VideoHandler) ExtractAudio(w http.ResponseWriter, r *http.Request) {
	if h.s3 == nil || h.store == nil || h.processor == nil {
		http.Error(w, `{"error":"storage or audio processor not configured"}`, http.StatusNotImplemented)
		return
	}
	user := UserFrom(r.Context())
	band, _, ok := h.getBand(w, r, user)
	if !ok {
		return
	}
	videoID, err := uuid.Parse(chi.URLParam(r, "videoID"))
	if err != nil {
		http.Error(w, `{"error":"invalid video id"}`, http.StatusBadRequest)
		return
	}
	v, err := h.queries.GetVideo(r.Context(), videoID)
	if err != nil || v == nil || v.BandID != band.ID || v.Status != "ready" {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}

	track := &models.Track{
		BandID:     band.ID,
		Title:      v.Title + " (audio)",
		UploadedBy: user.ID,
		FilePath:   "",
		Status:     "processing",
	}
	if err := h.queries.CreateTrack(r.Context(), track); err != nil {
		slog.Error("videos: create extracted audio track", "error", err)
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	if v.SetID != nil {
		_ = h.queries.UpdateTrackSet(r.Context(), track.ID, v.SetID)
		track.SetID = v.SetID
	}
	_ = h.queries.UpdateVideoMeta(r.Context(), v.ID, band.ID, v.Title, v.Description, v.SetID, &track.ID, v.RecordedAt)
	track.Uploader = user

	go h.runExtractVideoAudio(band.ID, v, track.ID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(track)
}

type combineSourceSpec struct {
	Kind string    `json:"kind"` // "video" or "track"
	ID   uuid.UUID `json:"id"`
}

type resolvedCombineSource struct {
	Kind  string
	Video *models.Video
	Track *models.Track
}

// CombineSetAudio stitches an ordered list of sources (360° video audio and/or
// uploaded audio tracks — e.g. Video 1 + Video 2 + phone recording after the
// camera battery died) into one continuous Jerboa audio Track assigned to the Set.
// POST /api/bands/{slug}/sets/{setID}/combine-audio
func (h *VideoHandler) CombineSetAudio(w http.ResponseWriter, r *http.Request) {
	if h.store == nil || h.processor == nil {
		http.Error(w, `{"error":"storage or audio processor not configured"}`, http.StatusNotImplemented)
		return
	}
	user := UserFrom(r.Context())
	band, _, ok := h.getBand(w, r, user)
	if !ok {
		return
	}
	setID, err := uuid.Parse(chi.URLParam(r, "setID"))
	if err != nil {
		http.Error(w, `{"error":"invalid set id"}`, http.StatusBadRequest)
		return
	}
	set, err := h.queries.GetSet(r.Context(), setID)
	if err != nil || set == nil || set.BandID != band.ID {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}

	var req struct {
		Title   string              `json:"title"`
		Sources []combineSourceSpec `json:"sources"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	if len(req.Sources) == 0 || len(req.Sources) > 24 {
		http.Error(w, `{"error":"sources must contain 1..24 items"}`, http.StatusBadRequest)
		return
	}

	var resolved []resolvedCombineSource
	for _, src := range req.Sources {
		switch src.Kind {
		case "video":
			if h.s3 == nil {
				http.Error(w, `{"error":"object storage not configured"}`, http.StatusNotImplemented)
				return
			}
			v, err := h.queries.GetVideo(r.Context(), src.ID)
			if err != nil || v == nil || v.BandID != band.ID || v.Status != "ready" {
				http.Error(w, `{"error":"invalid or unready video source"}`, http.StatusBadRequest)
				return
			}
			resolved = append(resolved, resolvedCombineSource{Kind: "video", Video: v})
		case "track":
			t, err := h.queries.GetTrack(r.Context(), src.ID)
			if err != nil || t == nil || t.BandID != band.ID || t.Status != "ready" || t.FilePath == "" {
				http.Error(w, `{"error":"invalid or unready track source"}`, http.StatusBadRequest)
				return
			}
			resolved = append(resolved, resolvedCombineSource{Kind: "track", Track: t})
		default:
			http.Error(w, `{"error":"source kind must be video or track"}`, http.StatusBadRequest)
			return
		}
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = set.Name + " (Full Audio)"
	}

	track := &models.Track{
		BandID:     band.ID,
		Title:      title,
		UploadedBy: user.ID,
		FilePath:   "",
		Status:     "processing",
	}
	if err := h.queries.CreateTrack(r.Context(), track); err != nil {
		slog.Error("sets: create combined audio track", "error", err)
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	_ = h.queries.UpdateTrackSet(r.Context(), track.ID, &set.ID)
	track.SetID = &set.ID
	track.Uploader = user

	go h.runCombineSetAudio(band.ID, set.ID, track.ID, resolved)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(track)
}

func (h *VideoHandler) runExtractVideoAudio(bandID uuid.UUID, v *models.Video, trackID uuid.UUID) {
	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("", "jerboa-extract-*")
	if err != nil {
		slog.Error("extract audio: mkdirtemp", "id", trackID, "error", err)
		h.queries.UpdateTrackError(ctx, trackID)
		return
	}
	defer os.RemoveAll(tmpDir)

	outM4A := filepath.Join(tmpDir, trackID.String()+".m4a")
	if err := h.extractVideoAudioToFile(ctx, v, tmpDir, outM4A); err != nil {
		slog.Error("extract audio failed", "video", v.ID, "track", trackID, "error", err)
		h.queries.UpdateTrackError(ctx, trackID)
		return
	}

	h.finalizeGeneratedTrack(ctx, bandID, trackID, outM4A)
}

func (h *VideoHandler) runCombineSetAudio(bandID, setID, trackID uuid.UUID, sources []resolvedCombineSource) {
	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("", "jerboa-combine-*")
	if err != nil {
		slog.Error("combine set audio: mkdirtemp", "set", setID, "error", err)
		h.queries.UpdateTrackError(ctx, trackID)
		return
	}
	defer os.RemoveAll(tmpDir)

	var inputPaths []string
	for i, src := range sources {
		if src.Kind == "track" {
			inputPaths = append(inputPaths, src.Track.FilePath)
			continue
		}
		partDir := filepath.Join(tmpDir, fmt.Sprintf("v%d", i))
		_ = os.MkdirAll(partDir, 0750)
		partM4A := filepath.Join(tmpDir, fmt.Sprintf("part_%02d.m4a", i))
		if err := h.extractVideoAudioToFile(ctx, src.Video, partDir, partM4A); err != nil {
			slog.Error("combine set audio: extract video part", "set", setID, "video", src.Video.ID, "error", err)
			h.queries.UpdateTrackError(ctx, trackID)
			return
		}
		inputPaths = append(inputPaths, partM4A)
	}

	outM4A := filepath.Join(tmpDir, trackID.String()+".m4a")
	if len(inputPaths) == 1 && strings.EqualFold(filepath.Ext(inputPaths[0]), ".m4a") && strings.HasPrefix(inputPaths[0], tmpDir) {
		if err := os.Rename(inputPaths[0], outM4A); err != nil {
			h.queries.UpdateTrackError(ctx, trackID)
			return
		}
	} else {
		args := []string{"-y", "-v", "error"}
		for _, p := range inputPaths {
			args = append(args, "-i", p)
		}
		// Normalize sample rate & stereo layout across mixed camera + phone inputs before concat.
		var fc strings.Builder
		for i := range inputPaths {
			fmt.Fprintf(&fc, "[%d:a]aresample=48000,aformat=sample_fmts=fltp:channel_layouts=stereo[a%d];", i, i)
		}
		for i := range inputPaths {
			fmt.Fprintf(&fc, "[a%d]", i)
		}
		fmt.Fprintf(&fc, "concat=n=%d:v=0:a=1[out]", len(inputPaths))

		args = append(args,
			"-filter_complex", fc.String(),
			"-map", "[out]",
			"-c:a", "aac", "-b:a", "192k", "-ar", "48000", "-ac", "2",
			"-movflags", "+faststart",
			outM4A,
		)
		cmd := exec.CommandContext(ctx, h.ffmpegPath, args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			slog.Error("combine set audio: ffmpeg concat failed", "set", setID, "error", err, "output", string(out))
			h.queries.UpdateTrackError(ctx, trackID)
			return
		}
	}

	h.finalizeGeneratedTrack(ctx, bandID, trackID, outM4A)
}

func (h *VideoHandler) finalizeGeneratedTrack(ctx context.Context, bandID, trackID uuid.UUID, localM4A string) {
	filePath, fileSize, err := h.store.Import(bandID, filepath.Base(localM4A), localM4A)
	if err != nil {
		slog.Error("finalize audio track: import", "id", trackID, "error", err)
		h.queries.UpdateTrackError(ctx, trackID)
		return
	}
	if err := h.queries.UpdateTrackFile(ctx, trackID, filePath, fileSize); err != nil {
		slog.Error("finalize audio track: update file", "id", trackID, "error", err)
		h.queries.UpdateTrackError(ctx, trackID)
		return
	}

	meta, err := h.processor.Probe(ctx, filePath)
	if err != nil {
		slog.Error("finalize audio track: probe", "id", trackID, "error", err)
		h.queries.UpdateTrackError(ctx, trackID)
		return
	}
	peaks, err := h.processor.GeneratePeaks(ctx, filePath)
	if err != nil {
		slog.Error("finalize audio track: peaks", "id", trackID, "error", err)
		h.queries.UpdateTrackError(ctx, trackID)
		return
	}
	if err := h.queries.UpdateTrackProcessed(ctx, trackID, peaks, meta.DurationMS, meta.Format, meta.SampleRate); err != nil {
		slog.Error("finalize audio track: update processed", "id", trackID, "error", err)
		return
	}
	if lufs, err := h.processor.MeasureLoudness(ctx, filePath); err == nil {
		_ = h.queries.UpdateTrackLoudness(ctx, trackID, lufs)
	}

	if h.hub != nil {
		h.hub.Broadcast("band:"+bandID.String(), WSMessage{
			Type:    "track.ready",
			Payload: map[string]any{"track_id": trackID},
		})
		h.hub.Broadcast("band:"+bandID.String(), WSMessage{
			Type:    "activity.update",
			Payload: map[string]string{"band_id": bandID.String()},
		})
	}
}

// extractVideoAudioToFile downloads audio.m4a directly from S3 when available,
// or falls back to rewriting v0/playlist.m3u8 with short-lived S3 presigned
// segment URLs and stream-copying the AAC audio track with ffmpeg.
func (h *VideoHandler) extractVideoAudioToFile(ctx context.Context, v *models.Video, workDir, destM4A string) error {
	audioKey := path.Join(v.StoragePrefix, "audio.m4a")
	if _, err := h.s3.Stat(ctx, audioKey); err == nil {
		rc, err := h.s3.Get(ctx, audioKey)
		if err == nil {
			defer rc.Close()
			f, err := os.Create(destM4A)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, rc)
			closeErr := f.Close()
			if copyErr == nil && closeErr == nil {
				return nil
			}
			_ = os.Remove(destM4A)
		}
	}

	// Fallback: fetch lowest-bandwidth HLS tier playlist and presign its segments for ffmpeg.
	tier := "v0"
	playlistKey := path.Join(v.StoragePrefix, tier, "playlist.m3u8")
	if _, err := h.s3.Stat(ctx, playlistKey); err != nil {
		tier = "v1"
		playlistKey = path.Join(v.StoragePrefix, tier, "playlist.m3u8")
	}

	rc, err := h.s3.Get(ctx, playlistKey)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", playlistKey, err)
	}
	defer rc.Close()

	var rewritten strings.Builder
	scanner := bufio.NewScanner(rc)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, `#EXT-X-MAP:URI="`) {
			inner := strings.TrimPrefix(line, `#EXT-X-MAP:URI="`)
			if end := strings.IndexByte(inner, '"'); end > 0 {
				rel := inner[:end]
				u, err := h.s3.PresignedURL(ctx, path.Join(v.StoragePrefix, tier, rel), 45*time.Minute)
				if err != nil {
					return err
				}
				rewritten.WriteString(`#EXT-X-MAP:URI="` + u + `"` + inner[end+1:] + "\n")
				continue
			}
		}
		if line != "" && !strings.HasPrefix(line, "#") {
			u, err := h.s3.PresignedURL(ctx, path.Join(v.StoragePrefix, tier, line), 45*time.Minute)
			if err != nil {
				return err
			}
			rewritten.WriteString(u + "\n")
			continue
		}
		rewritten.WriteString(line + "\n")
	}
	if err := scanner.Err(); err != nil {
		return err
	}

	localM3U8 := filepath.Join(workDir, "audio_extract.m3u8")
	if err := os.WriteFile(localM3U8, []byte(rewritten.String()), 0600); err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, h.ffmpegPath,
		"-y", "-v", "error",
		"-protocol_whitelist", "file,http,https,tcp,tls,crypto",
		"-allowed_extensions", "ALL",
		"-i", localM3U8,
		"-vn",
		"-c:a", "copy",
		"-movflags", "+faststart",
		destM4A,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg extract audio: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
