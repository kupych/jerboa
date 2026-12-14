package main

import (
	"strings"
	"testing"
)

func TestGroupCameraTakes(t *testing.T) {
	files := []string{
		"/mnt/cam/DCIM/Camera01/LRV_20261212_133126_01_001.lrv",
		"/mnt/cam/DCIM/Camera01/LRV_20261212_133126_01_001.insv",
		"/mnt/cam/DCIM/Camera01/VID_20261212_133126_00_001.insv",
		"/mnt/cam/DCIM/Camera01/VID_20261212_133126_10_001.insv",
		"/mnt/cam/DCIM/Camera01/VID_20261212_142220_00_004.insv",
		"/mnt/cam/DCIM/Camera01/VID_20261212_142220_00_003.insv",
	}

	takes := groupCameraTakes(files)
	if len(takes) != 2 {
		t.Fatalf("got %d takes, want 2: %+v", len(takes), takes)
	}

	if takes[0].SourceKey != "VID_20261212_133126_00_001" || len(takes[0].Files) != 1 {
		t.Errorf("take 0 = %+v, want VID_20261212_133126_00_001 with 1 chapter", takes[0])
	}
	if takes[1].SourceKey != "VID_20261212_142220_00_003" || len(takes[1].Files) != 2 {
		t.Errorf("take 1 = %+v, want VID_20261212_142220_00_003 with 2 chapters", takes[1])
	}
	if !strings.HasSuffix(takes[1].Files[0], "_003.insv") || !strings.HasSuffix(takes[1].Files[1], "_004.insv") {
		t.Errorf("take 1 chapters out of order: %v", takes[1].Files)
	}
	if takes[1].RecordedAt == nil || !strings.Contains(takes[1].Title, "2026-12-12 14:22") {
		t.Errorf("take 1 title/date = (%q, %v)", takes[1].Title, takes[1].RecordedAt)
	}
}

func TestFormatMasterPlaylist(t *testing.T) {
	tiers := buildHLSTiers(videoProbeInfo{Width: 5760, Height: 2880, HasAudio: true})
	if len(tiers) != 2 {
		t.Fatalf("got %d tiers, want 2", len(tiers))
	}
	m := formatMasterPlaylist(tiers, true)
	if !strings.Contains(m, `RESOLUTION=2880x1440,CODECS="avc1.640033,mp4a.40.2"`) {
		t.Errorf("missing v0 H.264 stream in master playlist:\n%s", m)
	}
	if !strings.Contains(m, `RESOLUTION=5760x2880,CODECS="hvc1.1.6.L153.B0,mp4a.40.2"`) {
		t.Errorf("missing v1 H.265 stream in master playlist:\n%s", m)
	}
}
