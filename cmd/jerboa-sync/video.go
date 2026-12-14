package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const videoUsage = `usage: jerboa-sync video <command> [flags]

Automated 360° camera pipeline:
  camera/SD -> fast local copy -> orbis-reframe stitch -> adaptive HLS -> Jerboa S3

commands:
  ingest [flags] [path ...]   scan camera/SD (or given paths), copy new takes
                              locally, then stitch, transcode HLS, and upload
  process [flags]             process takes already queued locally
  status                      show local queue and remote band videos
  config [flags]              show or update local video pipeline settings

ingest / process flags:
  --copy-only                 only copy new takes off the camera/SD, skip processing
  --dry-run                   show what would be copied/processed without changing anything
  --size WxH                  equirect output size (default from config or 5760x2880)
  --bitrate KBPS              stitched master bitrate (default 100000)
  --stab MODE                 off | lean | horizon | direction (default horizon)
  --lens-guard G              auto | none | standard | premium (default auto)
  --work-dir DIR              local staging directory (default ~/.local/share/jerboa-sync/video)
  --reframe-bin PATH          path to orbis-reframe's reframe_export binary
  --keep-raw                  keep copied .insv files after verified upload
  --keep-stitched             keep stitched equirect .mp4 after verified upload
  --no-notify                 disable desktop notifications (notify-send)
`

type videoQueue struct {
	Items []*videoJob `json:"items"`
}

type videoJob struct {
	SourceKey    string     `json:"source_key"`
	Title        string     `json:"title"`
	RecordedAt   *time.Time `json:"recorded_at,omitempty"`
	Chapters     []string   `json:"chapters"`       // basenames copied into raw/<source_key>/
	State        string     `json:"state"`          // copied | stitched | transcoded | done | failed
	VideoID      string     `json:"video_id,omitempty"`
	DurationMS   int64      `json:"duration_ms,omitempty"`
	Width        int        `json:"width,omitempty"`
	Height       int        `json:"height,omitempty"`
	FPS          float64    `json:"fps,omitempty"`
	TotalSize    int64      `json:"total_size,omitempty"`
	HasPoster    bool       `json:"has_poster,omitempty"`
	HasAudio     bool       `json:"has_audio,omitempty"`
	LastError    string     `json:"last_error,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

type videoRunOpts struct {
	CopyOnly bool
	DryRun   bool
	Notify   bool
	VC       VideoConfig
}

type cameraTake struct {
	SourceKey  string
	Title      string
	RecordedAt *time.Time
	Files      []string // ordered chapter paths on camera/source
}

type remoteVideo struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	SourceKey string `json:"source_key"`
	Status    string `json:"status"`
}

func runVideoCmd(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(videoUsage)
		return 0
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "config":
		return runVideoConfig(rest)
	case "status":
		return runVideoStatus()
	case "ingest":
		return runVideoIngest(rest, false)
	case "process":
		return runVideoIngest(rest, true)
	default:
		fmt.Fprintf(os.Stderr, "unknown video command %q\n\n%s", sub, videoUsage)
		return 2
	}
}

func effectiveVideoConfig(overrides VideoConfig) VideoConfig {
	vc := stored.Video
	if overrides.WorkDir != "" {
		vc.WorkDir = overrides.WorkDir
	}
	if overrides.ReframeBin != "" {
		vc.ReframeBin = overrides.ReframeBin
	}
	if overrides.FFmpegBin != "" {
		vc.FFmpegBin = overrides.FFmpegBin
	}
	if overrides.FFprobeBin != "" {
		vc.FFprobeBin = overrides.FFprobeBin
	}
	if overrides.Size != "" {
		vc.Size = overrides.Size
	}
	if overrides.BitrateKbps > 0 {
		vc.BitrateKbps = overrides.BitrateKbps
	}
	if overrides.Stab != "" {
		vc.Stab = overrides.Stab
	}
	if overrides.LensGuard != "" {
		vc.LensGuard = overrides.LensGuard
	}
	if overrides.KeepRaw {
		vc.KeepRaw = true
	}
	if overrides.KeepStitched {
		vc.KeepStitched = true
	}

	if vc.WorkDir == "" {
		vc.WorkDir = defaultVideoWorkDir()
	}
	if vc.ReframeBin == "" {
		vc.ReframeBin = detectReframeBin()
	}
	if vc.FFmpegBin == "" {
		vc.FFmpegBin = "ffmpeg"
	}
	if vc.FFprobeBin == "" {
		vc.FFprobeBin = "ffprobe"
	}
	if vc.Size == "" {
		vc.Size = "5760x2880"
	}
	if vc.BitrateKbps <= 0 {
		vc.BitrateKbps = 100000
	}
	if vc.Stab == "" {
		vc.Stab = "horizon"
	}
	if vc.LensGuard == "" {
		vc.LensGuard = "auto"
	}
	return vc
}

func defaultVideoWorkDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", "jerboa-video-work")
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "jerboa-sync", "video")
	}
	return filepath.Join(home, ".local", "share", "jerboa-sync", "video")
}

func detectReframeBin() string {
	if p, err := exec.LookPath("reframe_export"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates := []string{
			filepath.Join(home, "Videos", "orbis-reframe-src", "build", "reframe_export"),
			filepath.Join(home, "work", "orbis-reframe", "build", "reframe_export"),
			filepath.Join(home, "src", "orbis-reframe", "build", "reframe_export"),
		}
		for _, c := range candidates {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				return c
			}
		}
	}
	return "reframe_export"
}

func runVideoConfig(args []string) int {
	changed := false
	for i := 0; i < len(args); i++ {
		next := func(flag string) string {
			if i+1 >= len(args) {
				fatalf("missing value for %s", flag)
			}
			i++
			return args[i]
		}
		switch args[i] {
		case "--work-dir":
			stored.Video.WorkDir = next("--work-dir")
			changed = true
		case "--reframe-bin":
			stored.Video.ReframeBin = next("--reframe-bin")
			changed = true
		case "--ffmpeg-bin":
			stored.Video.FFmpegBin = next("--ffmpeg-bin")
			changed = true
		case "--ffprobe-bin":
			stored.Video.FFprobeBin = next("--ffprobe-bin")
			changed = true
		case "--size":
			stored.Video.Size = next("--size")
			changed = true
		case "--bitrate":
			n, err := strconv.Atoi(next("--bitrate"))
			if err != nil || n <= 0 {
				fatalf("invalid --bitrate")
			}
			stored.Video.BitrateKbps = n
			changed = true
		case "--stab":
			stored.Video.Stab = next("--stab")
			changed = true
		case "--lens-guard":
			stored.Video.LensGuard = next("--lens-guard")
			changed = true
		case "--keep-raw":
			stored.Video.KeepRaw = true
			changed = true
		case "--no-keep-raw":
			stored.Video.KeepRaw = false
			changed = true
		case "--keep-stitched":
			stored.Video.KeepStitched = true
			changed = true
		case "--no-keep-stitched":
			stored.Video.KeepStitched = false
			changed = true
		case "-h", "--help":
			fmt.Print(videoUsage)
			return 0
		default:
			fatalf("unknown flag %q", args[i])
		}
	}
	if changed {
		if err := saveStored(stored); err != nil {
			fatalf("save config: %v", err)
		}
		fmt.Println("saved video configuration.")
	}
	vc := effectiveVideoConfig(VideoConfig{})
	fmt.Printf("work_dir      : %s\n", vc.WorkDir)
	fmt.Printf("reframe_bin   : %s\n", vc.ReframeBin)
	fmt.Printf("ffmpeg_bin    : %s\n", vc.FFmpegBin)
	fmt.Printf("ffprobe_bin   : %s\n", vc.FFprobeBin)
	fmt.Printf("size          : %s\n", vc.Size)
	fmt.Printf("bitrate_kbps  : %d\n", vc.BitrateKbps)
	fmt.Printf("stab          : %s\n", vc.Stab)
	fmt.Printf("lens_guard    : %s\n", vc.LensGuard)
	fmt.Printf("keep_raw      : %v\n", vc.KeepRaw)
	fmt.Printf("keep_stitched : %v\n", vc.KeepStitched)
	return 0
}

func runVideoStatus() int {
	vc := effectiveVideoConfig(VideoConfig{})
	q := loadVideoQueue(vc.WorkDir)
	fmt.Printf("Local queue (%s): %d item(s)\n", vc.WorkDir, len(q.Items))
	for _, it := range q.Items {
		extra := ""
		if it.LastError != "" {
			extra = "  err=" + it.LastError
		}
		fmt.Printf("  [%-10s] %s  (%s, %d chapter(s))%s\n", it.State, it.SourceKey, it.Title, len(it.Chapters), extra)
	}

	cfg, err := resolveConfig()
	if err != nil {
		fmt.Printf("\nRemote: not paired (%v)\n", err)
		return 0
	}
	client := &http.Client{Timeout: 30 * time.Second}
	remote, err := listRemoteVideos(client, cfg)
	if err != nil {
		fmt.Printf("\nRemote (%s / %s): error: %v\n", cfg.ServerURL, cfg.BandSlug, err)
		return 1
	}
	fmt.Printf("\nRemote videos (%s / %s): %d\n", cfg.ServerURL, cfg.BandSlug, len(remote))
	for _, rv := range remote {
		fmt.Printf("  [%-9s] %-28s  %s\n", rv.Status, rv.SourceKey, rv.Title)
	}
	return 0
}

func runVideoIngest(args []string, processOnly bool) int {
	opts := videoRunOpts{Notify: true}
	var sources []string
	for i := 0; i < len(args); i++ {
		next := func(flag string) string {
			if i+1 >= len(args) {
				fatalf("missing value for %s", flag)
			}
			i++
			return args[i]
		}
		switch args[i] {
		case "--copy-only":
			opts.CopyOnly = true
		case "--dry-run":
			opts.DryRun = true
		case "--no-notify":
			opts.Notify = false
		case "--work-dir":
			opts.VC.WorkDir = next("--work-dir")
		case "--reframe-bin":
			opts.VC.ReframeBin = next("--reframe-bin")
		case "--size":
			opts.VC.Size = next("--size")
		case "--bitrate":
			n, err := strconv.Atoi(next("--bitrate"))
			if err != nil || n <= 0 {
				fatalf("invalid --bitrate")
			}
			opts.VC.BitrateKbps = n
		case "--stab":
			opts.VC.Stab = next("--stab")
		case "--lens-guard":
			opts.VC.LensGuard = next("--lens-guard")
		case "--keep-raw":
			opts.VC.KeepRaw = true
		case "--keep-stitched":
			opts.VC.KeepStitched = true
		case "-h", "--help":
			fmt.Print(videoUsage)
			return 0
		default:
			if strings.HasPrefix(args[i], "-") {
				fatalf("unknown flag %q", args[i])
			}
			sources = append(sources, args[i])
		}
	}
	opts.VC = effectiveVideoConfig(opts.VC)

	cfg, err := resolveConfig()
	if err != nil {
		fatalf("%v — run: jerboa-sync pair --server https://your-jerboa-server", err)
	}
	if err := os.MkdirAll(opts.VC.WorkDir, 0750); err != nil {
		fatalf("create work dir: %v", err)
	}

	client := &http.Client{Timeout: 10 * time.Minute}
	remote, err := listRemoteVideos(client, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: couldn't query remote videos (%v); deduplicating against local queue only\n", err)
	}
	remoteReady := make(map[string]bool)
	for _, rv := range remote {
		if rv.SourceKey != "" && rv.Status == "ready" {
			remoteReady[rv.SourceKey] = true
		}
	}

	// Stage 1: Discover and copy new takes off the camera/SD.
	if !processOnly {
		if len(sources) == 0 {
			sources = discoverCameraSources()
		}
		if len(sources) == 0 {
			fmt.Println("No mounted camera / SD card volumes found.")
		} else {
			fmt.Printf("Scanning %d source path(s)...\n", len(sources))
			takes := discoverTakes(sources)
			fmt.Printf("Found %d take(s).\n", len(takes))

			copied := 0
			q := loadVideoQueue(opts.VC.WorkDir)
			byKey := make(map[string]*videoJob, len(q.Items))
			for _, it := range q.Items {
				byKey[it.SourceKey] = it
			}

			for _, t := range takes {
				if remoteReady[t.SourceKey] {
					fmt.Printf("  skip  %s (already uploaded)\n", t.SourceKey)
					continue
				}
				if existing, ok := byKey[t.SourceKey]; ok && existing.State != "failed" {
					fmt.Printf("  skip  %s (already queued: %s)\n", t.SourceKey, existing.State)
					continue
				}
				if opts.DryRun {
					fmt.Printf("  [dry-run] copy %s (%d chapter(s)) -> %s\n", t.SourceKey, len(t.Files), filepath.Join(opts.VC.WorkDir, "raw", t.SourceKey))
					continue
				}

				rawDir := filepath.Join(opts.VC.WorkDir, "raw", t.SourceKey)
				if err := os.MkdirAll(rawDir, 0750); err != nil {
					fmt.Fprintf(os.Stderr, "  error %s: %v\n", t.SourceKey, err)
					continue
				}
				var chapters []string
				copyErr := error(nil)
				for _, srcPath := range t.Files {
					base := filepath.Base(srcPath)
					dstPath := filepath.Join(rawDir, base)
					fmt.Printf("  copy  %s -> %s ... ", base, rawDir)
					if err := copyFileAtomic(srcPath, dstPath); err != nil {
						fmt.Printf("FAILED: %v\n", err)
						copyErr = err
						break
					}
					fmt.Println("done")
					chapters = append(chapters, base)
				}
				if copyErr != nil {
					continue
				}

				job := &videoJob{
					SourceKey:  t.SourceKey,
					Title:      t.Title,
					RecordedAt: t.RecordedAt,
					Chapters:   chapters,
					State:      "copied",
					UpdatedAt:  time.Now(),
				}
				if old, ok := byKey[t.SourceKey]; ok {
					*old = *job
				} else {
					q.Items = append(q.Items, job)
					byKey[t.SourceKey] = job
				}
				saveVideoQueue(opts.VC.WorkDir, q)
				copied++
			}

			if copied > 0 && opts.Notify && !opts.DryRun {
				msg := fmt.Sprintf("Copied %d new 360° take(s) — safe to unplug camera.", copied)
				if !opts.CopyOnly {
					msg += " Starting stitch & upload…"
				}
				sendDesktopNotify("Jerboa Video Ingest", msg)
			}
		}
	}

	if opts.CopyOnly {
		return 0
	}

	// Stage 2-4: Exclusive worker processes queued takes (stitch -> HLS -> upload).
	lockPath := filepath.Join(opts.VC.WorkDir, "process.lock")
	lockFile, acquired, err := acquireProcessLock(lockPath)
	if err != nil {
		fatalf("acquire process lock: %v", err)
	}
	if !acquired {
		fmt.Println("Another jerboa-sync video worker is already processing the queue; newly copied takes will be picked up.")
		return 0
	}
	defer releaseProcessLock(lockFile)

	failed := 0
	for {
		// Re-read queue on every iteration so takes copied while we were rendering are picked up!
		q := loadVideoQueue(opts.VC.WorkDir)
		var nextJob *videoJob
		for _, it := range q.Items {
			if it.State != "done" && it.State != "failed" {
				nextJob = it
				break
			}
		}
		if nextJob == nil {
			break
		}

		if opts.DryRun {
			fmt.Printf("  [dry-run] process %s (state=%s)\n", nextJob.SourceKey, nextJob.State)
			break
		}

		fmt.Printf("\n=== Processing %s (%s) ===\n", nextJob.SourceKey, nextJob.Title)
		if err := processVideoJob(client, cfg, opts.VC, nextJob, q); err != nil {
			fmt.Fprintf(os.Stderr, "FAILED %s: %v\n", nextJob.SourceKey, err)
			nextJob.State = "failed"
			nextJob.LastError = err.Error()
			nextJob.UpdatedAt = time.Now()
			saveVideoQueue(opts.VC.WorkDir, q)
			if opts.Notify {
				sendDesktopNotify("Jerboa Video Ingest Failed", fmt.Sprintf("%s: %v", nextJob.Title, err))
			}
			failed++
			continue
		}

		nextJob.State = "done"
		nextJob.LastError = ""
		nextJob.UpdatedAt = time.Now()
		saveVideoQueue(opts.VC.WorkDir, q)

		if opts.Notify {
			sendDesktopNotify("Jerboa Video Ready", fmt.Sprintf("Uploaded 360° video: %s", nextJob.Title))
		}
	}

	if failed > 0 {
		return 1
	}
	return 0
}

func processVideoJob(client *http.Client, cfg *Config, vc VideoConfig, job *videoJob, q *videoQueue) error {
	rawDir := filepath.Join(vc.WorkDir, "raw", job.SourceKey)
	stitchedDir := filepath.Join(vc.WorkDir, "stitched")
	hlsDir := filepath.Join(vc.WorkDir, "hls", job.SourceKey)
	stitchedMP4 := filepath.Join(stitchedDir, job.SourceKey+".mp4")

	// 1. Stitch with reframe_export
	if job.State == "copied" {
		if len(job.Chapters) == 0 {
			return errors.New("job has no chapter files")
		}
		firstChapter := filepath.Join(rawDir, job.Chapters[0])
		if _, err := os.Stat(firstChapter); err != nil {
			return fmt.Errorf("missing raw chapter %s: %w", firstChapter, err)
		}
		if err := os.MkdirAll(stitchedDir, 0750); err != nil {
			return err
		}
		if _, err := os.Stat(stitchedMP4); err != nil {
			partMP4 := filepath.Join(stitchedDir, job.SourceKey+".part.mp4")
			_ = os.Remove(partMP4)
			args := []string{
				firstChapter,
				partMP4,
				"--equirect",
				"--size", vc.Size,
				"--bitrate", strconv.Itoa(vc.BitrateKbps),
				"--stab", vc.Stab,
				"--lens-guard", vc.LensGuard,
				"--audio",
			}
			fmt.Printf("  [1/3 stitch] %s %s\n", vc.ReframeBin, strings.Join(args, " "))
			cmd := exec.Command(vc.ReframeBin, args...)
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				_ = os.Remove(partMP4)
				return fmt.Errorf("reframe_export failed: %w", err)
			}
			if err := os.Rename(partMP4, stitchedMP4); err != nil {
				return err
			}
		}
		job.State = "stitched"
		job.UpdatedAt = time.Now()
		saveVideoQueue(vc.WorkDir, q)
	}

	// 2. Probe + Poster + Adaptive fMP4 HLS transcode
	if job.State == "stitched" {
		info, err := probeVideoFile(vc.FFprobeBin, stitchedMP4)
		if err != nil {
			return fmt.Errorf("ffprobe stitched mp4: %w", err)
		}
		job.DurationMS = info.DurationMS
		job.Width = info.Width
		job.Height = info.Height
		job.FPS = info.FPS
		job.HasAudio = info.HasAudio

		if err := os.MkdirAll(hlsDir, 0750); err != nil {
			return err
		}

		// Poster thumbnail: rectilinear front view at 10% into the recording.
		posterPath := filepath.Join(hlsDir, "poster.jpg")
		if _, err := os.Stat(posterPath); err != nil {
			seekSec := (float64(info.DurationMS) / 1000.0) * 0.10
			if seekSec > 30 {
				seekSec = 30
			}
			pCmd := exec.Command(vc.FFmpegBin,
				"-y", "-v", "error",
				"-ss", fmt.Sprintf("%.2f", seekSec),
				"-i", stitchedMP4,
				"-vf", "v360=e:flat:h_fov=105:v_fov=65:w=1280:h=720",
				"-frames:v", "1", "-q:v", "3",
				posterPath,
			)
			if err := pCmd.Run(); err == nil {
				job.HasPoster = true
			}
		} else {
			job.HasPoster = true
		}

		// Audio-only track (fast AAC stream-copy) so Jerboa can extract audio-only
		// or combine set audio in <1s without reading HLS segments.
		if info.HasAudio {
			audioPath := filepath.Join(hlsDir, "audio.m4a")
			if _, err := os.Stat(audioPath); err != nil {
				aCmd := exec.Command(vc.FFmpegBin,
					"-y", "-v", "error",
					"-i", stitchedMP4,
					"-vn", "-c:a", "copy", "-movflags", "+faststart",
					audioPath,
				)
				_ = aCmd.Run()
			}
		}

		fmt.Printf("  [2/3 hls]    transcoding adaptive fMP4 tiers -> %s\n", hlsDir)
		if err := transcodeHLS(vc.FFmpegBin, stitchedMP4, hlsDir, info); err != nil {
			return fmt.Errorf("hls transcode: %w", err)
		}

		totalSize, err := hlsDirSize(hlsDir)
		if err != nil {
			return err
		}
		job.TotalSize = totalSize
		job.State = "transcoded"
		job.UpdatedAt = time.Now()
		saveVideoQueue(vc.WorkDir, q)
	}

	// 3. Upload HLS tree directly to Jerboa's S3 bucket via presigned PUTs
	if job.State == "transcoded" {
		fmt.Printf("  [3/3 upload] uploading %s to %s / %s\n", humanSize(job.TotalSize), cfg.ServerURL, cfg.BandSlug)
		if err := uploadHLSToJerboa(client, cfg, job, hlsDir, q, vc.WorkDir); err != nil {
			return fmt.Errorf("upload: %w", err)
		}
	}

	// Cleanup transient files after verified upload.
	_ = os.RemoveAll(hlsDir)
	if !vc.KeepRaw {
		_ = os.RemoveAll(rawDir)
	}
	if !vc.KeepStitched {
		_ = os.Remove(stitchedMP4)
	}
	return nil
}

// --- Discovery & Chapter Grouping ---

var (
	instaChapterRe = regexp.MustCompile(`^((?:PRO_)?VID)_(\d{8})_(\d{6})_00_(\d+)\.(?i:insv)$`)
	instaSecondRe  = regexp.MustCompile(`^(?:PRO_)?VID_\d{8}_\d{6}_10_\d+\.(?i:insv)$`)
)

func discoverCameraSources() []string {
	var dirs []string
	user := os.Getenv("USER")
	roots := []string{}
	if user != "" {
		roots = append(roots, filepath.Join("/run/media", user), filepath.Join("/media", user))
	}
	roots = append(roots, "/Volumes", "/mnt")

	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			vol := filepath.Join(root, e.Name())
			camDir := filepath.Join(vol, "DCIM", "Camera01")
			if st, err := os.Stat(camDir); err == nil && st.IsDir() {
				dirs = append(dirs, camDir)
				continue
			}
			// Fallback: check DCIM or volume root for .insv / .osv
			if has360Clips(filepath.Join(vol, "DCIM")) {
				dirs = append(dirs, filepath.Join(vol, "DCIM"))
			} else if has360Clips(vol) {
				dirs = append(dirs, vol)
			}
		}
	}
	return dirs
}

func has360Clips(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext == ".insv" || ext == ".osv" || ext == ".360" {
			return true
		}
	}
	return false
}

func discoverTakes(paths []string) []cameraTake {
	var rawFiles []string
	seen := map[string]bool{}
	addFile := func(p string) {
		abs, err := filepath.Abs(p)
		if err != nil || seen[abs] {
			return
		}
		ext := strings.ToLower(filepath.Ext(abs))
		if ext != ".insv" && ext != ".osv" && ext != ".360" {
			return
		}
		seen[abs] = true
		rawFiles = append(rawFiles, abs)
	}

	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			addFile(p)
			continue
		}
		rootDepth := strings.Count(filepath.Clean(p), string(filepath.Separator))
		_ = filepath.WalkDir(p, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				depth := strings.Count(filepath.Clean(path), string(filepath.Separator)) - rootDepth
				if depth > 3 {
					return filepath.SkipDir
				}
				return nil
			}
			addFile(path)
			return nil
		})
	}

	return groupCameraTakes(rawFiles)
}

// groupCameraTakes groups chaptered Insta360 recordings (e.g.
// VID_20261212_142220_00_003.insv + _004.insv) into single logical takes,
// skipping LRV_* proxies and *_10_*.insv second-lens files.
func groupCameraTakes(files []string) []cameraTake {
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)

	type group struct {
		take cameraTake
	}
	groups := map[string]*group{}
	var order []string

	for _, f := range sorted {
		base := filepath.Base(f)
		lower := strings.ToLower(base)
		if strings.HasPrefix(lower, "lrv_") || instaSecondRe.MatchString(base) {
			continue
		}
		if m := instaChapterRe.FindStringSubmatch(base); m != nil {
			dir := filepath.Dir(f)
			gkey := dir + "\x00" + m[1] + "_" + m[2] + "_" + m[3]
			g, ok := groups[gkey]
			if !ok {
				stem := strings.TrimSuffix(base, filepath.Ext(base))
				title, recAt := parseTitleFromFilename(stem)
				g = &group{
					take: cameraTake{
						SourceKey:  stem,
						Title:      title,
						RecordedAt: recAt,
					},
				}
				groups[gkey] = g
				order = append(order, gkey)
			}
			g.take.Files = append(g.take.Files, f)
			continue
		}

		stem := strings.TrimSuffix(base, filepath.Ext(base))
		title, recAt := parseTitleFromFilename(stem)
		gkey := "single\x00" + f
		groups[gkey] = &group{
			take: cameraTake{
				SourceKey:  stem,
				Title:      title,
				RecordedAt: recAt,
				Files:      []string{f},
			},
		}
		order = append(order, gkey)
	}

	out := make([]cameraTake, 0, len(order))
	for _, k := range order {
		out = append(out, groups[k].take)
	}
	return out
}

func parseTitleFromFilename(stem string) (string, *time.Time) {
	re := regexp.MustCompile(`(\d{4})(\d{2})(\d{2})_(\d{2})(\d{2})(\d{2})`)
	if m := re.FindStringSubmatch(stem); m != nil {
		tsStr := fmt.Sprintf("%s-%s-%s %s:%s:%s", m[1], m[2], m[3], m[4], m[5], m[6])
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", tsStr, time.Local); err == nil {
			utc := t.UTC()
			return fmt.Sprintf("360° Rehearsal %s-%s-%s %s:%s", m[1], m[2], m[3], m[4], m[5]), &utc
		}
	}
	return stem, nil
}

// --- Media Probing & Adaptive HLS Transcode ---

type videoProbeInfo struct {
	DurationMS int64
	Width      int
	Height     int
	FPS        float64
	HasAudio   bool
}

func probeVideoFile(ffprobeBin, filePath string) (videoProbeInfo, error) {
	cmd := exec.Command(ffprobeBin,
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		filePath,
	)
	out, err := cmd.Output()
	if err != nil {
		return videoProbeInfo{}, err
	}
	var parsed struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType    string `json:"codec_type"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			AvgFrameRate string `json:"avg_frame_rate"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return videoProbeInfo{}, err
	}
	var info videoProbeInfo
	if d, err := strconv.ParseFloat(parsed.Format.Duration, 64); err == nil && d > 0 {
		info.DurationMS = int64(d * 1000)
	}
	for _, s := range parsed.Streams {
		switch s.CodecType {
		case "video":
			if info.Width == 0 {
				info.Width = s.Width
				info.Height = s.Height
				info.FPS = parseFFprobeRate(s.AvgFrameRate)
			}
		case "audio":
			info.HasAudio = true
		}
	}
	return info, nil
}

func parseFFprobeRate(s string) float64 {
	numStr, denStr, ok := strings.Cut(s, "/")
	if !ok {
		f, _ := strconv.ParseFloat(s, 64)
		return f
	}
	num, err1 := strconv.ParseFloat(numStr, 64)
	den, err2 := strconv.ParseFloat(denStr, 64)
	if err1 != nil || err2 != nil || den == 0 {
		return 0
	}
	return num / den
}

type hlsTier struct {
	Name       string
	Width      int
	Height     int
	Codec      string // "h264" or "h265"
	BitrateM   int
	MaxrateM   int
	AudioKbps  int
	CodecTag   string
	BandwidthB int
}

func buildHLSTiers(info videoProbeInfo) []hlsTier {
	tiers := []hlsTier{
		{
			Name:       "v0",
			Width:      2880,
			Height:     1440,
			Codec:      "h264",
			BitrateM:   10,
			MaxrateM:   14,
			AudioKbps:  160,
			CodecTag:   "avc1.640033",
			BandwidthB: 10500000,
		},
	}
	// Add high-res H.265 tier when source exceeds the mobile tier.
	if info.Width >= 3840 && info.Height >= 1920 {
		w, h := info.Width, info.Height
		if w > 5760 {
			w, h = 5760, 2880
		}
		tiers = append(tiers, hlsTier{
			Name:       "v1",
			Width:      w,
			Height:     h,
			Codec:      "h265",
			BitrateM:   24,
			MaxrateM:   34,
			AudioKbps:  192,
			CodecTag:   "hvc1.1.6.L153.B0",
			BandwidthB: 24500000,
		})
	}
	return tiers
}

func formatMasterPlaylist(tiers []hlsTier, hasAudio bool) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	for _, t := range tiers {
		codecs := t.CodecTag
		if hasAudio {
			codecs += ",mp4a.40.2"
		}
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,RESOLUTION=%dx%d,CODECS=%q\n", t.BandwidthB, t.Width, t.Height, codecs)
		fmt.Fprintf(&b, "%s/playlist.m3u8\n", t.Name)
	}
	return b.String()
}

func transcodeHLS(ffmpegBin, inputMP4, hlsDir string, info videoProbeInfo) error {
	tiers := buildHLSTiers(info)
	gop := 120
	if info.FPS > 0 {
		gop = int(info.FPS*4 + 0.5)
	}

	for _, t := range tiers {
		tierDir := filepath.Join(hlsDir, t.Name)
		doneMarker := filepath.Join(tierDir, ".tier_done")
		if _, err := os.Stat(doneMarker); err == nil {
			continue
		}
		_ = os.RemoveAll(tierDir)
		if err := os.MkdirAll(tierDir, 0750); err != nil {
			return err
		}

		// Try NVENC first; fall back automatically to software x264/x265.
		if err := runTierEncode(ffmpegBin, inputMP4, tierDir, t, info, gop, true); err != nil {
			fmt.Printf("    (%s nvenc unavailable, falling back to CPU encoder)\n", t.Name)
			_ = os.RemoveAll(tierDir)
			_ = os.MkdirAll(tierDir, 0750)
			if err := runTierEncode(ffmpegBin, inputMP4, tierDir, t, info, gop, false); err != nil {
				return err
			}
		}
		if err := os.WriteFile(doneMarker, []byte("ok\n"), 0600); err != nil {
			return err
		}
	}

	master := formatMasterPlaylist(tiers, info.HasAudio)
	return os.WriteFile(filepath.Join(hlsDir, "master.m3u8"), []byte(master), 0644)
}

func runTierEncode(ffmpegBin, inputMP4, tierDir string, t hlsTier, info videoProbeInfo, gop int, useNVENC bool) error {
	args := []string{"-y", "-v", "warning", "-stats", "-i", inputMP4}
	if info.Width != t.Width || info.Height != t.Height {
		args = append(args, "-vf", fmt.Sprintf("scale=%d:%d:flags=lanczos", t.Width, t.Height))
	}

	switch {
	case t.Codec == "h264" && useNVENC:
		args = append(args,
			"-c:v", "h264_nvenc", "-preset", "p5", "-rc", "vbr", "-cq", "23",
			"-b:v", fmt.Sprintf("%dM", t.BitrateM),
			"-maxrate", fmt.Sprintf("%dM", t.MaxrateM),
			"-bufsize", fmt.Sprintf("%dM", t.MaxrateM*2),
			"-pix_fmt", "yuv420p",
		)
	case t.Codec == "h264":
		args = append(args,
			"-c:v", "libx264", "-preset", "medium", "-crf", "22",
			"-maxrate", fmt.Sprintf("%dM", t.MaxrateM),
			"-bufsize", fmt.Sprintf("%dM", t.MaxrateM*2),
			"-pix_fmt", "yuv420p",
		)
	case t.Codec == "h265" && useNVENC:
		args = append(args,
			"-c:v", "hevc_nvenc", "-preset", "p5", "-rc", "vbr", "-cq", "24",
			"-b:v", fmt.Sprintf("%dM", t.BitrateM),
			"-maxrate", fmt.Sprintf("%dM", t.MaxrateM),
			"-bufsize", fmt.Sprintf("%dM", t.MaxrateM*2),
			"-pix_fmt", "yuv420p", "-tag:v", "hvc1",
		)
	default:
		args = append(args,
			"-c:v", "libx265", "-preset", "medium", "-crf", "24",
			"-maxrate", fmt.Sprintf("%dM", t.MaxrateM),
			"-bufsize", fmt.Sprintf("%dM", t.MaxrateM*2),
			"-pix_fmt", "yuv420p", "-tag:v", "hvc1",
		)
	}

	args = append(args, "-g", strconv.Itoa(gop), "-keyint_min", strconv.Itoa(gop))
	if useNVENC {
		args = append(args, "-no-scenecut", "1")
	} else {
		args = append(args, "-sc_threshold", "0")
	}
	if info.HasAudio {
		args = append(args, "-c:a", "aac", "-b:a", fmt.Sprintf("%dk", t.AudioKbps), "-ac", "2", "-ar", "48000")
	} else {
		args = append(args, "-an")
	}
	args = append(args,
		"-strict", "unofficial",
		"-f", "hls",
		"-hls_time", "4",
		"-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(tierDir, "seg_%05d.m4s"),
		filepath.Join(tierDir, "playlist.m3u8"),
	)

	fmt.Printf("    tier %s (%dx%d %s, %s)...\n", t.Name, t.Width, t.Height, t.Codec, map[bool]string{true: "nvenc", false: "cpu"}[useNVENC])
	cmd := exec.Command(ffmpegBin, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// --- Jerboa API & Parallel Resumable S3 Upload ---

func listRemoteVideos(client *http.Client, cfg *Config) ([]remoteVideo, error) {
	u := fmt.Sprintf("%s/api/bands/%s/videos?include_uploading=1", cfg.ServerURL, cfg.BandSlug)
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out []remoteVideo
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func uploadHLSToJerboa(client *http.Client, cfg *Config, job *videoJob, hlsDir string, q *videoQueue, workDir string) error {
	// 1. Create (or resume) remote video record.
	if job.VideoID == "" {
		payload := map[string]any{
			"title":      job.Title,
			"source_key": job.SourceKey,
			"projection": "equirect360",
		}
		if job.RecordedAt != nil {
			payload["recorded_at"] = job.RecordedAt.Format(time.RFC3339)
		}
		var created remoteVideo
		if err := postVideoJSON(client, cfg, fmt.Sprintf("/api/bands/%s/videos", cfg.BandSlug), payload, &created); err != nil {
			return fmt.Errorf("create video: %w", err)
		}
		job.VideoID = created.ID
		saveVideoQueue(workDir, q)
		if created.Status == "ready" {
			fmt.Println("    already marked ready on server; skipping upload.")
			return nil
		}
	}

	// 2. Collect all files under hlsDir (excluding local dotfiles like .tier_done, .uploaded.json).
	var assets []string
	var masterAsset string
	err := filepath.WalkDir(hlsDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		rel, err := filepath.Rel(hlsDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "master.m3u8" {
			masterAsset = rel
		} else {
			assets = append(assets, rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if masterAsset == "" {
		return errors.New("master.m3u8 missing in HLS directory")
	}
	sort.Strings(assets)
	// Always upload master.m3u8 last so Complete verifies the whole tree landed.
	assets = append(assets, masterAsset)

	// Load resume manifest of already-uploaded assets.
	manifestPath := filepath.Join(hlsDir, ".uploaded.json")
	uploadedSet := map[string]bool{}
	if data, err := os.ReadFile(manifestPath); err == nil {
		_ = json.Unmarshal(data, &uploadedSet)
	}
	var manifestMu sync.Mutex
	markUploaded := func(rel string) {
		manifestMu.Lock()
		uploadedSet[rel] = true
		data, _ := json.Marshal(uploadedSet)
		_ = os.WriteFile(manifestPath, data, 0600)
		manifestMu.Unlock()
	}

	var pending []string
	for _, rel := range assets {
		if !uploadedSet[rel] {
			pending = append(pending, rel)
		}
	}
	if len(pending) > 0 {
		// Batch presign URLs (200 per request).
		presigned := make(map[string]string, len(pending))
		const batchSize = 200
		for i := 0; i < len(pending); i += batchSize {
			end := i + batchSize
			if end > len(pending) {
				end = len(pending)
			}
			var res struct {
				URLs map[string]string `json:"urls"`
			}
			endpoint := fmt.Sprintf("/api/bands/%s/videos/%s/upload-urls", cfg.BandSlug, job.VideoID)
			if err := postVideoJSON(client, cfg, endpoint, map[string]any{"files": pending[i:end]}, &res); err != nil {
				return fmt.Errorf("presign batch: %w", err)
			}
			for k, v := range res.URLs {
				presigned[k] = v
			}
		}

		// Upload all non-master files concurrently (6 workers), then master.m3u8 last.
		var nonMaster []string
		uploadMaster := false
		for _, rel := range pending {
			if rel == "master.m3u8" {
				uploadMaster = true
			} else {
				nonMaster = append(nonMaster, rel)
			}
		}

		var doneCount atomic.Int64
		var doneBytes atomic.Int64
		var printMu sync.Mutex
		total := int64(len(pending))
		var totalBytes int64
		fileSizes := make(map[string]int64, len(pending))
		for _, rel := range pending {
			if st, err := os.Stat(filepath.Join(hlsDir, filepath.FromSlash(rel))); err == nil {
				fileSizes[rel] = st.Size()
				totalBytes += st.Size()
			}
		}
		startTime := time.Now()
		printProgress := func(n, b int64) {
			elapsed := time.Since(startTime).Seconds()
			pct := 0.0
			if totalBytes > 0 {
				pct = float64(b) * 100 / float64(totalBytes)
			}
			speed := 0.0
			etaStr := "--"
			if elapsed > 0.5 && b > 0 {
				speed = float64(b) / elapsed
				rem := float64(totalBytes - b)
				if rem > 0 && speed > 0 {
					eta := time.Duration(rem/speed) * time.Second
					etaStr = eta.Round(time.Second).String()
				} else {
					etaStr = "0s"
				}
			}
			printMu.Lock()
			fmt.Printf("\r    uploaded %d/%d · %s/%s (%.1f%%) · %.1f MB/s · ETA %s   ",
				n, total, humanSize(b), humanSize(totalBytes), pct, speed/(1024*1024), etaStr)
			printMu.Unlock()
		}

		var firstErr error
		var errOnce sync.Once

		ch := make(chan string, len(nonMaster))
		for _, rel := range nonMaster {
			ch <- rel
		}
		close(ch)

		workers := 6
		if len(nonMaster) < workers {
			workers = len(nonMaster)
		}
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for rel := range ch {
					fullPath := filepath.Join(hlsDir, filepath.FromSlash(rel))
					if err := putFileWithRetry(client, presigned[rel], fullPath, contentTypeForHLS(rel)); err != nil {
						errOnce.Do(func() { firstErr = fmt.Errorf("%s: %w", rel, err) })
						return
					}
					markUploaded(rel)
					n := doneCount.Add(1)
					b := doneBytes.Add(fileSizes[rel])
					printProgress(n, b)
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			fmt.Println()
			return firstErr
		}

		if uploadMaster {
			fullPath := filepath.Join(hlsDir, "master.m3u8")
			if err := putFileWithRetry(client, presigned["master.m3u8"], fullPath, contentTypeForHLS("master.m3u8")); err != nil {
				fmt.Println()
				return fmt.Errorf("master.m3u8: %w", err)
			}
			markUploaded("master.m3u8")
			n := doneCount.Add(1)
			b := doneBytes.Add(fileSizes["master.m3u8"])
			printProgress(n, b)
		}
		fmt.Println()
	}

	// 3. Complete video on server.
	completeBody := map[string]any{
		"duration_ms": job.DurationMS,
		"width":       job.Width,
		"height":      job.Height,
		"fps":         job.FPS,
		"total_size":  job.TotalSize,
		"has_poster":  job.HasPoster,
	}
	endpoint := fmt.Sprintf("/api/bands/%s/videos/%s/complete", cfg.BandSlug, job.VideoID)
	if err := postVideoJSON(client, cfg, endpoint, completeBody, nil); err != nil {
		return fmt.Errorf("complete video: %w", err)
	}
	fmt.Printf("    ready: %s/band/%s/video/%s\n", cfg.ServerURL, cfg.BandSlug, job.VideoID)
	return nil
}

func postVideoJSON(client *http.Client, cfg *Config, endpoint string, body any, out any) error {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return err
	}
	req, _ := http.NewRequest("POST", cfg.ServerURL+endpoint, &buf)
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func putFileWithRetry(client *http.Client, presignedURL, filePath, contentType string) error {
	if presignedURL == "" {
		return errors.New("missing presigned upload URL")
	}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(1<<uint(attempt-1)) * time.Second)
		}
		st, err := os.Stat(filePath)
		if err != nil {
			return err
		}
		f, err := os.Open(filePath)
		if err != nil {
			return err
		}
		req, _ := http.NewRequest("PUT", presignedURL, f)
		req.ContentLength = st.Size()
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := client.Do(req)
		f.Close()
		if err != nil {
			lastErr = err
			continue
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("S3 PUT HTTP %d", resp.StatusCode)
		if resp.StatusCode == 403 || resp.StatusCode == 400 {
			return lastErr
		}
	}
	return lastErr
}

func contentTypeForHLS(rel string) string {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".m4s":
		return "video/iso.segment"
	case ".mp4":
		return "video/mp4"
	case ".m4a":
		return "audio/mp4"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	default:
		return "application/octet-stream"
	}
}

// --- Queue Persistence, Copy, Notification Helpers ---

func queueFilePath(workDir string) string {
	return filepath.Join(workDir, "queue.json")
}

func loadVideoQueue(workDir string) *videoQueue {
	q := &videoQueue{}
	data, err := os.ReadFile(queueFilePath(workDir))
	if err == nil {
		_ = json.Unmarshal(data, q)
	}
	return q
}

func saveVideoQueue(workDir string, q *videoQueue) {
	_ = os.MkdirAll(workDir, 0750)
	data, err := json.MarshalIndent(q, "", "  ")
	if err != nil {
		return
	}
	p := queueFilePath(workDir)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err == nil {
		_ = os.Rename(tmp, p)
	}
}

func copyFileAtomic(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	if dstInfo, err := os.Stat(dst); err == nil && dstInfo.Size() == srcInfo.Size() {
		return nil // already copied cleanly
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	part := dst + ".part"
	out, err := os.Create(part)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(part)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(part)
		return err
	}
	return os.Rename(part, dst)
}

func hlsDirSize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func sendDesktopNotify(title, body string) {
	if runtime.GOOS == "linux" {
		if bin, err := exec.LookPath("notify-send"); err == nil {
			_ = exec.Command(bin, "-a", "Jerboa Sync", title, body).Run()
		}
	}
}
