package server

import (
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"jerboa/internal/auth"
	"jerboa/internal/audio"
	"jerboa/internal/config"
	"jerboa/internal/db"
	"jerboa/internal/email"
	"jerboa/internal/storage"
)

func NewRouter(cfg *config.Config, queries *db.Queries, authProvider *auth.Provider, store *storage.Store, s3, mirrorS3 *storage.S3Client, processor *audio.Processor, webFS fs.FS) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Compress(5))
	r.Use(CORSMiddleware(cfg.BaseURL))
	r.Use(SecurityHeadersMiddleware(strings.HasPrefix(cfg.BaseURL, "https://")))

	// Rate-limit unauthenticated auth endpoints (magic link + OIDC login).
	authLimiter := RateLimitMiddleware(10, time.Minute)

	hub := NewHub(queries, cfg.BaseURL)
	mailer := email.NewMailer(cfg)
	mix := NewMixBuilder(queries, hub)
	authH := NewAuthHandler(authProvider, queries, mailer, cfg.BaseURL, cfg.DevAuth)
	bandH := NewBandHandler(queries, cfg.BaseURL, mailer)
	trackH := NewTrackHandler(queries, store, processor, hub, mix, cfg.MaxUploadMB)
	commentH := NewCommentHandler(queries, hub)
	songH := NewSongHandler(queries)
	importH := NewImportHandler(queries, store, processor, hub, cfg.YTDLPCookies)
	setH := NewSetHandler(queries)
	chatH := NewChatHandler(queries, hub)
	feedbackH := NewFeedbackHandler(queries, store)
	adminH := NewAdminHandler(queries)
	eventsH := NewEventsHandler(queries)
	overdubH := NewOverdubHandler(queries, store, processor, hub, mix)
	demucsH := NewDemucsHandler(queries, store, processor, hub, mix, cfg.ReplicateToken, cfg.ReplicateDemucsModel)
	activityH := NewActivityHandler(queries)
	fileH := NewFileHandler(queries, s3, cfg.MaxFileMB)
	videoH := NewVideoHandler(queries, store, s3, processor, hub, cfg.FFmpegPath)
	syncH := NewSyncHandler(queries, store, processor, hub, cfg.MaxUploadMB, cfg.BinDir, mirrorS3, cfg.MaxFileMB)
	pairH := NewPairHandler(queries, cfg.BaseURL)

	// Auth routes (no auth middleware). Rate-limited to slow brute-force
	// and mailer abuse on the magic-link send endpoint.
	r.Group(func(r chi.Router) {
		r.Use(authLimiter)
		r.Get("/auth/login", authH.Login)
		r.Get("/auth/demo", authH.DemoLogin)
		r.Get("/auth/callback", authH.Callback)
		r.Get("/auth/invite/{token}", authH.InviteLogin)
		r.Post("/auth/magic-link", authH.SendMagicLink)
		r.Get("/auth/magic-link/verify", authH.VerifyMagicLink)

		// Device pairing for the sync utility and the Reaper script. Start is
		// unauthenticated and creates a row, so it stays under the strict limit.
		r.Post("/api/pair/start", pairH.Start)
	})

	// Pair polling gets its own, looser limit. Clients poll every couple of
	// seconds while someone finds the tab, logs in and picks a band — well past
	// 10 requests a minute. Codes are 8 characters from a 31-symbol alphabet
	// and expire in 10 minutes, so this doesn't make guessing one practical.
	r.Group(func(r chi.Router) {
		r.Use(RateLimitMiddleware(120, time.Minute))
		r.Post("/api/pair/poll", pairH.Poll)
	})

	// One-line installer and the token-free binary it fetches. Public on
	// purpose: the binary holds no credentials until it pairs.
	r.Group(func(r chi.Router) {
		r.Use(RateLimitMiddleware(30, time.Minute))
		r.Get("/install.sh", syncH.InstallScript)
		r.Get("/dl/jerboa-sync/{platform}", syncH.GenericBinary)
		r.Get("/dl/jerbert.icns", syncH.AppIcon)
	})

	// Authenticated routes
	r.Group(func(r chi.Router) {
		r.Use(AuthMiddleware(queries))
		r.Use(BlockDemoWrites)

		r.Post("/auth/logout", authH.Logout)
		r.Get("/auth/me", authH.Me)
		r.Patch("/auth/me", authH.UpdateProfile)

		// Bands
		r.Get("/api/bands", bandH.List)
		r.Post("/api/bands", bandH.Create)
		r.Get("/api/bands/{slug}", bandH.Get)
		r.Patch("/api/bands/{slug}", bandH.UpdateBand)
		r.Post("/api/bands/{slug}/invite", bandH.Invite)
		r.Post("/api/invite/{token}", bandH.AcceptInvite)
		r.Post("/api/bands/{slug}/members", bandH.AddMember)
		r.Delete("/api/bands/{slug}/members/{userID}", bandH.RemoveMember)
		r.Patch("/api/bands/{slug}/members/{userID}", bandH.UpdateMemberRole)

		// Songs
		r.Get("/api/bands/{slug}/songs", songH.List)
		r.Post("/api/bands/{slug}/songs", songH.Create)
		r.Get("/api/bands/{slug}/songs/{songID}", songH.Get)
		r.Patch("/api/bands/{slug}/songs/{songID}", songH.Update)
		r.Delete("/api/bands/{slug}/songs/{songID}", songH.Delete)
		r.Get("/api/bands/{slug}/songs/{songID}/sets", songH.ListSets)
		r.Get("/api/bands/{slug}/songs/{songID}/takes", songH.ListSetTakes)
		r.Patch("/api/bands/{slug}/tracks/{trackID}/song", songH.AssignTrack)

		// Tracks
		r.Get("/api/bands/{slug}/tracks", trackH.List)
		r.Post("/api/bands/{slug}/tracks", trackH.Upload)
		r.Post("/api/bands/{slug}/tracks/import", importH.ImportURL)
		r.Post("/api/bands/{slug}/tracks/{trackID}/retry", importH.RetryImport)
		r.Get("/api/bands/{slug}/tracks/{trackID}", trackH.Get)
		r.Get("/api/bands/{slug}/tracks/{trackID}/stream", trackH.Stream)
		r.Patch("/api/bands/{slug}/tracks/{trackID}", trackH.UpdateMeta)
		r.Patch("/api/bands/{slug}/tracks/{trackID}/tags", trackH.UpdateTags)
		r.Patch("/api/bands/{slug}/tracks/{trackID}/gain", trackH.UpdateGain)
		r.Patch("/api/bands/{slug}/tracks/{trackID}/mute", trackH.UpdateMuted)
		r.Get("/api/bands/{slug}/tracks/{trackID}/personnel", trackH.ListPersonnel)
		r.Post("/api/bands/{slug}/tracks/{trackID}/personnel", trackH.AddPersonnel)
		r.Delete("/api/bands/{slug}/tracks/{trackID}/personnel/{userID}", trackH.RemovePersonnel)
		r.Delete("/api/bands/{slug}/tracks/{trackID}", trackH.Delete)

		// Overdubs
		r.Get("/api/bands/{slug}/tracks/{trackID}/overdubs", overdubH.List)
		r.Post("/api/bands/{slug}/tracks/{trackID}/overdubs", overdubH.Upload)
		r.Patch("/api/bands/{slug}/tracks/{trackID}/overdubs/{overdubID}/offset", overdubH.UpdateOffset)
		r.Post("/api/bands/{slug}/tracks/{trackID}/overdubs/link", overdubH.LinkOverdub)
		r.Post("/api/bands/{slug}/tracks/{trackID}/overdubs/vote", overdubH.Vote)
		r.Post("/api/bands/{slug}/tracks/{trackID}/overdubs/bounce", overdubH.Bounce)
		r.Post("/api/bands/{slug}/tracks/{trackID}/overdubs/bounce-mix", overdubH.BounceMix)
		r.Post("/api/bands/{slug}/tracks/{trackID}/overdubs/scrub", overdubH.Scrub)
		r.Delete("/api/bands/{slug}/tracks/{trackID}/bounce-versions", overdubH.PurgeBounceVersions)
		r.Post("/api/bands/{slug}/tracks/{trackID}/restore", overdubH.RestoreOriginal)

		// Demucs (stem separation via Replicate)
		r.Post("/api/bands/{slug}/tracks/{trackID}/demucs", demucsH.Separate)

		// Sets
		r.Get("/api/bands/{slug}/sets", setH.List)
		r.Post("/api/bands/{slug}/sets", setH.Create)
		r.Get("/api/bands/{slug}/sets/{setID}", setH.Get)
		r.Get("/api/bands/{slug}/sets/{setID}/perform", setH.Perform)
		r.Patch("/api/bands/{slug}/sets/{setID}", setH.Update)
		r.Delete("/api/bands/{slug}/sets/{setID}", setH.Delete)
		r.Put("/api/bands/{slug}/sets/{setID}/items", setH.ReplaceItems)
		r.Patch("/api/bands/{slug}/tracks/{trackID}/set", setH.AssignTrack)

		// Chat
		r.Get("/api/bands/{slug}/chat", chatH.List)
		r.Post("/api/bands/{slug}/chat", chatH.Send)

		// Activity / Unread
		r.Get("/api/activity/unread", activityH.Unread)
		r.Get("/api/activity/feed", activityH.Feed)
		r.Get("/api/bands/{slug}/activity", activityH.BandFeed)
		r.Post("/api/bands/{slug}/seen", activityH.MarkSeen)

		// Comments
		r.Get("/api/tracks/{trackID}/comments", commentH.List)
		r.Post("/api/tracks/{trackID}/comments", commentH.Create)
		r.Put("/api/comments/{commentID}", commentH.Update)
		r.Delete("/api/comments/{commentID}", commentH.Delete)

		// Feedback
		r.Post("/api/feedback", feedbackH.Create)
		r.Get("/api/feedback", feedbackH.List)
		r.Patch("/api/feedback/{feedbackID}", feedbackH.UpdateStatus)
		r.Get("/api/feedback/{feedbackID}/image", feedbackH.ServeImage)

		// Reaper sync
		r.Get("/api/bands/{slug}/sync/sessions", syncH.Sessions)
		r.Get("/api/bands/{slug}/sync/state/{sessionName}", syncH.State)
		r.Post("/api/bands/{slug}/sync/file", syncH.UploadFile)
		r.Post("/api/bands/{slug}/sync/baked", syncH.UploadBaked)
		r.Post("/api/bands/{slug}/sync/rpp", syncH.UploadRPP)
		r.Get("/api/bands/{slug}/sync/binary", syncH.DownloadBinary)
		r.Get("/api/bands/{slug}/sync/rpp/{trackID}", syncH.ServeRPP)

		// GarageBand project mirror (files live in the B2 bucket)
		r.Get("/api/bands/{slug}/mirror/projects", syncH.MirrorProjects)
		r.Get("/api/bands/{slug}/mirror/files", syncH.MirrorFiles)
		r.Post("/api/bands/{slug}/mirror/claim", syncH.MirrorClaim)
		r.Delete("/api/bands/{slug}/mirror/projects", syncH.MirrorDeleteProject)
		r.Post("/api/bands/{slug}/mirror/upload-url", syncH.MirrorUploadURL)
		r.Post("/api/bands/{slug}/mirror/commit", syncH.MirrorCommit)
		r.Get("/api/bands/{slug}/mirror/download-url", syncH.MirrorDownloadURL)
		r.Delete("/api/bands/{slug}/mirror/files", syncH.MirrorDelete)

		r.Post("/api/pair/authorize", pairH.Authorize)

		// Band files
		r.Get("/api/bands/{slug}/files", fileH.List)
		r.Post("/api/bands/{slug}/files", fileH.Upload)
		r.Get("/api/bands/{slug}/files/{fileID}/download", fileH.Download)
		r.Delete("/api/bands/{slug}/files/{fileID}", fileH.Delete)

		// Band files – resumable multipart upload (browser → S3 direct)
		r.Post("/api/bands/{slug}/files/multipart/initiate", fileH.InitiateMultipart)
		r.Get("/api/bands/{slug}/files/multipart/part", fileH.PresignPart)
		r.Get("/api/bands/{slug}/files/multipart/parts", fileH.ListParts)
		r.Post("/api/bands/{slug}/files/multipart/complete", fileH.CompleteMultipart)
		r.Delete("/api/bands/{slug}/files/multipart", fileH.AbortMultipart)

		// 360° Videos (HLS fMP4 stored in S3)
		r.Get("/api/bands/{slug}/videos", videoH.List)
		r.Post("/api/bands/{slug}/videos", videoH.Create)
		r.Get("/api/bands/{slug}/videos/{videoID}", videoH.Get)
		r.Patch("/api/bands/{slug}/videos/{videoID}", videoH.Update)
		r.Delete("/api/bands/{slug}/videos/{videoID}", videoH.Delete)
		r.Post("/api/bands/{slug}/videos/{videoID}/upload-urls", videoH.PresignUploadURLs)
		r.Post("/api/bands/{slug}/videos/{videoID}/complete", videoH.Complete)
		r.Post("/api/bands/{slug}/videos/{videoID}/extract-audio", videoH.ExtractAudio)
		r.Post("/api/bands/{slug}/sets/{setID}/combine-audio", videoH.CombineSetAudio)
		r.Get("/api/bands/{slug}/videos/{videoID}/hls/*", videoH.ServeHLS)
		r.Get("/api/videos/{videoID}/comments", videoH.ListComments)
		r.Post("/api/videos/{videoID}/comments", videoH.CreateComment)
		r.Put("/api/video-comments/{commentID}", videoH.UpdateComment)
		r.Delete("/api/video-comments/{commentID}", videoH.DeleteComment)

		// Analytics events
		r.Post("/api/events", eventsH.Ingest)
		r.Get("/api/admin/events/sessions", eventsH.ListSessions)
		r.Get("/api/admin/events/session", eventsH.GetSession)

		// Admin
		r.Get("/api/admin/overview", adminH.Overview)
		r.Delete("/api/admin/users/{userID}", adminH.DeleteUser)
		r.Delete("/api/admin/invites/{inviteID}", adminH.DeleteInvite)
		r.Post("/api/admin/backfill-loudness", trackH.BackfillLoudness)

		// WebSocket
		r.Handle("/ws", hub)
	})

	// Serve frontend (SPA fallback)
	if webFS != nil {
		fileServer := http.FileServer(http.FS(webFS))
		r.Get("/*", func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/")
			if path == "" {
				path = "index.html"
			}

			// index.html and sw.js must never be cached — the browser/PWA
			// needs the latest version to pick up new content-hashed bundles.
			// Hashed assets (*.js, *.css with fingerprints in the name) are
			// immutable and can be cached indefinitely.
			switch {
			case path == "index.html", path == "sw.js":
				w.Header().Set("Cache-Control", "no-store")
			case strings.HasPrefix(path, "assets/"):
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}

			if f, err := webFS.Open(path); err == nil {
				f.Close()
				fileServer.ServeHTTP(w, r)
				return
			}

			// SPA fallback: serve index.html for unmatched routes
			w.Header().Set("Cache-Control", "no-store")
			r.URL.Path = "/"
			fileServer.ServeHTTP(w, r)
		})
	}

	return r
}
