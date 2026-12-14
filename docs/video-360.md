# 360° Rehearsal Videos

Jerboa can host and play back interactive 360° equirectangular rehearsal videos directly inside a band's **videos** tab (`/band/:slug/videos`), complete with:

- WebGL equirectangular player (mouse/touch pan with inertia, scroll/pinch FOV zoom, mobile gyroscope/accelerometer look, fullscreen, keyboard shortcuts)
- Adaptive fMP4 HLS streaming (2.8K H.264 mobile/fallback + 5.7K H.265 desktop)
- Private per-band S3 streaming (Jerboa serves tiny `.m3u8` playlists and 302-redirects segments straight to short-lived Hetzner S3 presigned URLs — zero video bandwidth through the VPS)
- Timestamped comments that can optionally pin the 360° look angle (`yaw`, `pitch`), plus optional links to a **Set** (for clickable song chapter markers) or **Track**

## Hetzner S3 Bucket CORS

Because WebGL reads video frames across the 302 redirect to S3 (`crossorigin="anonymous"`), ensure your `JERBOA_S3_BUCKET` CORS policy allows `GET` and `HEAD` (in addition to `PUT` for uploads) from your Jerboa origin (or `*`):

```json
[
  {
    "AllowedOrigins": ["https://jerboa.dad"],
    "AllowedMethods": ["GET", "HEAD", "PUT"],
    "AllowedHeaders": ["*"],
    "ExposeHeaders": ["ETag", "Content-Length", "Content-Range"],
    "MaxAgeSeconds": 3600
  }
]
```

## Automated Camera Plug-In Pipeline (Linux)

### 1. Pair `jerboa-sync` with your band (once)

```sh
jerboa-sync pair --server https://jerboa.dad
```

### 2. Configure the local stitcher (optional — auto-detected if in `~/Videos/orbis-reframe-src/build/reframe_export`)

```sh
jerboa-sync video config \
  --reframe-bin ~/Videos/orbis-reframe-src/build/reframe_export \
  --size 5760x2880 \
  --stab horizon
```

### 3. Enable automatic plug-in ingest

```sh
./extras/video-ingest/install.sh
```

Now whenever you plug in your Insta360 X5 in **USB Disk (U-Disk)** mode or insert its microSD card:

1. `jerboa-video-watch.path` detects the mount under `/run/media/$USER` and starts `jerboa-video-ingest.service`.
2. New takes (automatically grouping chaptered `.insv` files and skipping already-uploaded takes) are copied into `~/.local/share/jerboa-sync/video/raw/`.
3. A desktop notification pops up as soon as the copy completes so you can unplug the camera right away.
4. In the background, `jerboa-sync` runs `reframe_export --equirect --stab horizon --audio`, transcodes the 2-tier fMP4 HLS ladder on your GPU (`h264_nvenc` + `hevc_nvenc`, with CPU fallback), uploads directly to S3 with resume support, and marks the video ready in Jerboa.

### Manual commands

```sh
# Ingest a specific folder or mounted camera right now:
jerboa-sync video ingest /path/to/camera/or/folder

# Dry-run to see what would be queued:
jerboa-sync video ingest --dry-run ~/Videos

# Resume processing already-copied takes:
jerboa-sync video process

# Check local queue and remote band videos:
jerboa-sync video status
```
