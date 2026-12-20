package bot

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var tinyJPEG = func() []byte {
	b, _ := base64.StdEncoding.DecodeString("/9j/4AAQSkZJRgABAQEASABIAAD/2wBDAP//////////////////////////////////////////////////////////////////////////////////////2wBDAf//////////////////////////////////////////////////////////////////////////////////////wAARCAAQABADAREAAhEBAxEB/8QAFAABAAAAAAAAAAAAAAAAAAAACf/EABQQAQAAAAAAAAAAAAAAAAAAAAD/xAAUAQEAAAAAAAAAAAAAAAAAAAAA/8QAFBEBAAAAAAAAAAAAAAAAAAAAAP/aAAwDAQACEQMRAD8AvwH/2Q==")
	return b
}()

func TestEnsureThumbFileDownloadsAndCachesJPEG(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(tinyJPEG)
	}))
	defer srv.Close()

	svc := &Service{
		thumbDir:   filepath.Join(t.TempDir(), "thumbs"),
		ffmpegPath: "ffmpeg",
		httpClient: &http.Client{Timeout: 5 * time.Second},
	}

	path, err := svc.ensureThumbFile(srv.URL + "/thumb.jpg")
	if err != nil {
		t.Fatalf("ensureThumbFile: %v", err)
	}
	if !strings.HasSuffix(path, ".jpg") {
		t.Errorf("path = %q, want .jpg", path)
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() == 0 {
		t.Fatalf("cached thumb missing/empty: stat=%v err=%v", st, err)
	}

	// Second call must hit the cache and return the same path.
	path2, err := svc.ensureThumbFile(srv.URL + "/thumb.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if path2 != path {
		t.Errorf("cache path changed: %q vs %q", path, path2)
	}
}

func TestEnsureThumbFileHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	svc := &Service{
		thumbDir:   filepath.Join(t.TempDir(), "thumbs"),
		ffmpegPath: "ffmpeg",
		httpClient: &http.Client{Timeout: 5 * time.Second},
	}
	if _, err := svc.ensureThumbFile(srv.URL + "/missing.jpg"); err == nil {
		t.Fatal("expected error for 404 thumbnail")
	}
}
