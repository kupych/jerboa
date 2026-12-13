package server

import "testing"

func TestSanitizeHLSAsset(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"master.m3u8", "master.m3u8"},
		{"/master.m3u8", "master.m3u8"},
		{"poster.jpg", "poster.jpg"},
		{"v0/playlist.m3u8", "v0/playlist.m3u8"},
		{"v1/init.mp4", "v1/init.mp4"},
		{"v1/seg_00042.m4s", "v1/seg_00042.m4s"},
	}
	for _, tc := range valid {
		got, ok := sanitizeHLSAsset(tc.in)
		if !ok || got != tc.want {
			t.Errorf("sanitizeHLSAsset(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
	}

	invalid := []string{
		"",
		"/",
		".",
		"..",
		"../secret.txt",
		"v0/../../other-band/master.m3u8",
		`v0\seg.m4s`,
		"v0/seg 1.m4s",
		"v0/seg?foo=bar",
	}
	for _, in := range invalid {
		if got, ok := sanitizeHLSAsset(in); ok {
			t.Errorf("sanitizeHLSAsset(%q) = (%q, true), want invalid", in, got)
		}
	}
}
