package bot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/PaulSonOfLars/gotgbot/v2"
)

const maxThumbBytes = 5 << 20 // 5 MiB

// ensureThumbFile downloads a thumbnail URL into the local thumb cache,
// normalizing it to JPEG when needed, and returns the file path. Any
// failure is non-fatal for playback: callers fall back to URL photos or
// plain text panels.
func (s *Service) ensureThumbFile(thumbURL string) (string, error) {
	if s.thumbDir == "" || thumbURL == "" {
		return "", fmt.Errorf("thumb cache not configured")
	}
	keyBytes := sha256.Sum256([]byte(thumbURL))
	key := hex.EncodeToString(keyBytes[:8])

	for _, ext := range []string{".jpg", ".png"} {
		p := filepath.Join(s.thumbDir, key+ext)
		if st, err := os.Stat(p); err == nil && st.Size() > 0 {
			return p, nil
		}
	}
	if err := os.MkdirAll(s.thumbDir, 0o755); err != nil {
		return "", err
	}

	client := s.httpClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, thumbURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/120.0 Safari/537.36")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("thumbnail HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxThumbBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) == 0 || len(raw) > maxThumbBytes {
		return "", fmt.Errorf("thumbnail size out of range: %d", len(raw))
	}
	contentType := http.DetectContentType(raw)

	partPath := filepath.Join(s.thumbDir, key+".part")
	if err := os.WriteFile(partPath, raw, 0o644); err != nil {
		return "", err
	}
	defer os.Remove(partPath)

	jpgPath := filepath.Join(s.thumbDir, key+".jpg")
	if contentType == "image/jpeg" {
		if err := os.Rename(partPath, jpgPath); err == nil {
			return jpgPath, nil
		}
	}
	// Normalize anything else (webp/png/…) to JPEG with ffmpeg.
	if s.ffmpegPath != "" {
		normPath := filepath.Join(s.thumbDir, key+".norm.jpg")
		ffCtx, ffCancel := context.WithTimeout(context.Background(), 15*time.Second)
		cmd := exec.CommandContext(ffCtx, s.ffmpegPath,
			"-y", "-hide_banner", "-loglevel", "error",
			"-i", partPath,
			"-frames:v", "1",
			"-vf", "scale=min(512\\,iw):-2",
			"-q:v", "3", normPath,
		)
		runErr := cmd.Run()
		ffCancel()
		if runErr == nil {
			if st, serr := os.Stat(normPath); serr == nil && st.Size() > 0 {
				_ = os.Rename(normPath, jpgPath)
				return jpgPath, nil
			}
		}
		_ = os.Remove(normPath)
	}
	if contentType == "image/png" {
		pngPath := filepath.Join(s.thumbDir, key+".png")
		if err := os.Rename(partPath, pngPath); err == nil {
			return pngPath, nil
		}
	}
	return "", fmt.Errorf("unsupported thumbnail content type %q", contentType)
}

// thumbMedia builds an InputMediaPhoto for editMessageMedia, preferring a
// freshly uploaded local file (via ensureThumbFile) and falling back to the
// remote URL. The returned closer must be closed after the API call.
func (s *Service) thumbMedia(thumbURL, caption string) (*gotgbot.InputMediaPhoto, io.Closer) {
	if path, err := s.ensureThumbFile(thumbURL); err == nil {
		if f, ferr := os.Open(path); ferr == nil {
			return &gotgbot.InputMediaPhoto{
				Media:     gotgbot.InputFileByReader("thumb.jpg", f),
				Caption:   caption,
				ParseMode: "HTML",
			}, f
		}
	}
	return &gotgbot.InputMediaPhoto{
		Media:     gotgbot.InputFileByURL(thumbURL),
		Caption:   caption,
		ParseMode: "HTML",
	}, nil
}
