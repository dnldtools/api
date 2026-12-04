package x

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"rest-api/internal/downloader"
)

func TestMatchesURL(t *testing.T) {
	p := New()
	ok := []string{
		"https://x.com/acdlite/status/974390255393505280",
		"https://twitter.com/acdlite/status/974390255393505280",
		"https://www.x.com/acdlite/status/974390255393505280",
		"https://x.com/acdlite",
	}
	bad := []string{
		"https://youtube.com/watch?v=abc",
		"https://threads.com/@zuck/post/abc",
	}
	for _, u := range ok {
		if !p.MatchesURL(u) {
			t.Fatalf("expected match: %s", u)
		}
	}
	for _, u := range bad {
		if p.MatchesURL(u) {
			t.Fatalf("expected no match: %s", u)
		}
	}
}

func TestResolveInvalidURL(t *testing.T) {
	p := New()
	if _, err := p.Resolve(t.Context(), downloader.DownloadRequest{URL: "https://x.com/acdlite"}); err == nil {
		t.Fatal("expected error for non-status url")
	}
}

func newSyndicationServer(t *testing.T, payload map[string]any) (*httptest.Server, *int) {
	t.Helper()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if !strings.HasPrefix(r.URL.Path, "/tweet-result") {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("id"); got == "" {
			t.Errorf("missing id param")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestResolveNativeVideoFirst(t *testing.T) {
	payload := map[string]any{
		"__typename": "Tweet",
		"text":       "At dawn from the gateway",
		"user":       map[string]any{"screen_name": "SpaceX"},
		"video": map[string]any{
			"poster":     "https://pbs.twimg.com/poster.jpg",
			"durationMs": float64(154000),
			"variants": []any{
				map[string]any{"type": "application/x-mpegURL", "src": "https://video.twimg.com/x.m3u8"},
				map[string]any{"type": "video/mp4", "src": "https://video.twimg.com/amplify_video/1/vid/avc1/640x360/a.mp4"},
				map[string]any{"type": "video/mp4", "src": "https://video.twimg.com/amplify_video/1/vid/avc1/1920x1080/b.mp4"},
			},
		},
	}
	srv, hits := newSyndicationServer(t, payload)

	p := NewWithConfig(Config{SyndicationBaseURL: srv.URL, BaseURL: "http://127.0.0.1:1"})
	res, err := p.Resolve(context.Background(), downloader.DownloadRequest{URL: "https://x.com/SpaceX/status/1732824684683784516"})
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if res.Metadata["source"] != "x_syndication" {
		t.Fatalf("expected native source, got %q", res.Metadata["source"])
	}
	if len(res.Formats) != 2 {
		t.Fatalf("expected 2 mp4 formats, got %d", len(res.Formats))
	}
	if res.Formats[0].Quality != "1920x1080" {
		t.Fatalf("expected highest quality first, got %q", res.Formats[0].Quality)
	}
	if res.Type != downloader.MediaVideo {
		t.Fatalf("expected video type, got %q", res.Type)
	}
	if res.DurationMs != 154000 {
		t.Fatalf("expected duration 154000, got %d", res.DurationMs)
	}
	if *hits != 1 {
		t.Fatalf("expected single native call, got %d", *hits)
	}
}

func TestResolveNativePhotos(t *testing.T) {
	payload := map[string]any{
		"__typename": "Tweet",
		"text":       "four photos",
		"user":       map[string]any{"screen_name": "NASA"},
		"photos": []any{
			map[string]any{"url": "https://pbs.twimg.com/media/1.jpg"},
			map[string]any{"url": "https://pbs.twimg.com/media/2.jpg"},
		},
	}
	srv, _ := newSyndicationServer(t, payload)

	p := NewWithConfig(Config{SyndicationBaseURL: srv.URL, BaseURL: "http://127.0.0.1:1"})
	res, err := p.Resolve(context.Background(), downloader.DownloadRequest{URL: "https://x.com/NASA/status/1732824684683784516"})
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if res.Metadata["source"] != "x_syndication" {
		t.Fatalf("expected native source, got %q", res.Metadata["source"])
	}
	if len(res.Formats) != 2 {
		t.Fatalf("expected 2 photos, got %d", len(res.Formats))
	}
	if res.Type != downloader.MediaImage {
		t.Fatalf("expected image type, got %q", res.Type)
	}
	if res.Thumbnail != "https://pbs.twimg.com/media/1.jpg" {
		t.Fatalf("unexpected thumbnail %q", res.Thumbnail)
	}
}

func TestResolveNativeFallsBackToExternal(t *testing.T) {
	syn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(syn.Close)

	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/SpaceX/status/1732824684683784516" {
			t.Errorf("unexpected fallback path: %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tweet": map[string]any{
				"text": "fallback",
				"media": map[string]any{
					"all": []any{
						map[string]any{"url": "https://video.twimg.com/f.mp4", "type": "video", "width": 640, "height": 360},
					},
				},
			},
		})
	}))
	t.Cleanup(ext.Close)

	p := NewWithConfig(Config{SyndicationBaseURL: syn.URL, BaseURL: ext.URL})
	res, err := p.Resolve(context.Background(), downloader.DownloadRequest{URL: "https://x.com/SpaceX/status/1732824684683784516"})
	if err != nil {
		t.Fatalf("expected fallback success, got %v", err)
	}
	if res.Metadata["source"] != "fxtwitter" {
		t.Fatalf("expected fallback source, got %q", res.Metadata["source"])
	}
}
