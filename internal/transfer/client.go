package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strings"
	"time"
)

// DownloadResult records one actual HTTP transfer attempt. Duration includes
// request setup, server wait/capacity time, response headers, and body read.
type DownloadResult struct {
	PeerID         string        `json:"peer_id,omitempty"`
	URL            string        `json:"url"`
	HTTPStatus     int           `json:"http_status,omitempty"`
	Duration       time.Duration `json:"-"`
	DurationMs     float64       `json:"duration_ms"`
	Bytes          int64         `json:"bytes_transferred"`
	ContentLength  int64         `json:"content_length,omitempty"`
	Success        bool          `json:"success"`
	ChecksumMatch  bool          `json:"checksum_match"`
	ExpectedSHA256 string        `json:"expected_sha256,omitempty"`
	ObservedSHA256 string        `json:"observed_sha256,omitempty"`
	Error          string        `json:"error,omitempty"`
	StartedAt      time.Time     `json:"started_at"`
}

// ProbeRTT measures a peer health-probe round trip without downloading the
// image. It is used to seed the latency input used by the adaptive scorer.
func ProbeRTT(ctx context.Context, baseURL string) (time.Duration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	baseURL = strings.TrimRight(baseURL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		return 0, err
	}
	client := &http.Client{Timeout: 5 * time.Second}
	start := time.Now()
	resp, err := client.Do(req)
	duration := time.Since(start)
	if err != nil {
		return duration, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return duration, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	return duration, nil
}

// Downloader performs real HTTP image downloads.
type Downloader struct {
	Client         *http.Client
	ExpectedSHA256 string
}

// NewDownloader creates a downloader with a bounded HTTP timeout.
func NewDownloader(timeout time.Duration) *Downloader {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Downloader{
		Client: &http.Client{Timeout: timeout},
	}
}

// Download fetches the peer's /image endpoint and measures the actual body
// transfer. A non-200 response, read error, or checksum mismatch is a failure;
// partial bytes are still recorded.
func (d *Downloader) Download(ctx context.Context, peerID, baseURL string) (result DownloadResult) {
	if ctx == nil {
		ctx = context.Background()
	}
	started := time.Now()
	result = DownloadResult{
		PeerID:         peerID,
		URL:            strings.TrimRight(baseURL, "/") + ImagePath,
		StartedAt:      started,
		ExpectedSHA256: d.ExpectedSHA256,
	}
	defer func() {
		result.Duration = time.Since(started)
		result.DurationMs = float64(result.Duration.Microseconds()) / 1000.0
	}()

	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, result.URL, nil)
	if err != nil {
		result.Error = fmt.Sprintf("create request: %v", err)
		return result
	}
	resp, err := client.Do(req)
	if err != nil {
		result.Error = fmt.Sprintf("HTTP request: %v", err)
		return result
	}
	defer resp.Body.Close()
	result.HTTPStatus = resp.StatusCode
	result.ContentLength = resp.ContentLength
	if resp.StatusCode != http.StatusOK {
		bytesRead, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		result.Bytes = bytesRead
		result.Error = fmt.Sprintf("unexpected HTTP status %d", resp.StatusCode)
		return result
	}

	hasher := sha256.New()
	counter := &countingHashWriter{hash: hasher}
	bytesRead, copyErr := io.Copy(counter, resp.Body)
	result.Bytes = bytesRead
	result.ObservedSHA256 = hex.EncodeToString(hasher.Sum(nil))
	if copyErr != nil {
		result.Error = fmt.Sprintf("read response: %v", copyErr)
		return result
	}
	if resp.ContentLength >= 0 && bytesRead != resp.ContentLength {
		result.Error = fmt.Sprintf("short response: read %d bytes, expected %d", bytesRead, resp.ContentLength)
		return result
	}
	if d.ExpectedSHA256 != "" {
		result.ChecksumMatch = strings.EqualFold(result.ObservedSHA256, d.ExpectedSHA256)
		if !result.ChecksumMatch {
			result.Error = fmt.Sprintf("checksum mismatch: expected %s, got %s", d.ExpectedSHA256, result.ObservedSHA256)
			return result
		}
	} else {
		result.ChecksumMatch = true
	}
	result.Success = true
	return result
}

type countingHashWriter struct {
	hash hash.Hash
}

func (w *countingHashWriter) Write(data []byte) (int, error) {
	return w.hash.Write(data)
}
