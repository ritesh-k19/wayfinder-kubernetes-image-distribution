package transfer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"wayfinder/internal/models"
)

func writeTestImage(t *testing.T, size int) (string, []byte) {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte((i * 31) % 251)
	}
	path := filepath.Join(t.TempDir(), "image.bin")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write test image: %v", err)
	}
	return path, data
}

func startTestServer(t *testing.T, imagePath string, capacity int) *Server {
	t.Helper()
	server, err := NewServer(ServerConfig{
		Name:                   "test-peer",
		ImagePath:              imagePath,
		ListenAddr:             "127.0.0.1:0",
		MaxConcurrentTransfers: capacity,
	})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Close(ctx)
	})
	return server
}

func TestHTTPServerAndDownloaderMeasureTransfer(t *testing.T) {
	imagePath, data := writeTestImage(t, 256*1024)
	server := startTestServer(t, imagePath, 2)
	downloader := NewDownloader(5 * time.Second)
	downloader.ExpectedSHA256 = server.ImageSHA256()

	result := downloader.Download(context.Background(), server.Name(), server.URL())
	if !result.Success {
		t.Fatalf("download failed: %+v", result)
	}
	if result.Bytes != int64(len(data)) {
		t.Fatalf("bytes = %d, want %d", result.Bytes, len(data))
	}
	if !result.ChecksumMatch || result.ObservedSHA256 != server.ImageSHA256() {
		t.Fatalf("checksum result = %+v", result)
	}
	if result.DurationMs <= 0 {
		t.Fatalf("duration = %f, want positive measured duration", result.DurationMs)
	}
	if rtt, err := ProbeRTT(context.Background(), server.URL()); err != nil || rtt < 0 {
		t.Fatalf("health probe RTT = %s, error = %v", rtt, err)
	}
	server.SetRejectImageRequests(true)
	failed := downloader.Download(context.Background(), server.Name(), server.URL())
	if failed.Success || failed.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("expected simulated selected-peer failure, got %+v", failed)
	}
	server.SetRejectImageRequests(false)
	stats := server.Stats()
	if stats.CompletedTransfers != 1 || stats.BytesServed != int64(len(data)) {
		t.Fatalf("unexpected server stats: %+v", stats)
	}
}

func TestHTTPServerSupportsConcurrentTransfers(t *testing.T) {
	imagePath, _ := writeTestImage(t, 128*1024)
	server := startTestServer(t, imagePath, 2)
	downloader := NewDownloader(5 * time.Second)
	downloader.ExpectedSHA256 = server.ImageSHA256()

	var wg sync.WaitGroup
	results := make(chan DownloadResult, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- downloader.Download(context.Background(), server.Name(), server.URL())
		}()
	}
	wg.Wait()
	close(results)
	for result := range results {
		if !result.Success {
			t.Fatalf("concurrent download failed: %+v", result)
		}
	}
	stats := server.Stats()
	if stats.MaxActiveTransfers < 2 {
		t.Fatalf("expected at least two simultaneous transfers, stats=%+v", stats)
	}
	if stats.CompletedTransfers != 4 {
		t.Fatalf("completed transfers = %d, want 4", stats.CompletedTransfers)
	}
}

func TestExecutorFallsBackAfterSelectedPeerFailure(t *testing.T) {
	imagePath, _ := writeTestImage(t, 64*1024)
	healthyServer := startTestServer(t, imagePath, 2)
	failingHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "simulated peer failure", http.StatusServiceUnavailable)
	}))
	defer failingHTTP.Close()

	peers := []*Peer{
		NewPeer("failing-peer", failingHTTP.URL, localityFor("rack-a"), "HEALTHY", 10, 10, 1, 0, "image.bin"),
		NewPeer("healthy-peer", healthyServer.URL(), localityFor("rack-b"), "HEALTHY", 20, 20, 20, 0, "image.bin"),
	}
	downloader := NewDownloader(5 * time.Second)
	downloader.ExpectedSHA256 = healthyServer.ImageSHA256()
	metrics := NewTransferMetrics()
	executor := NewExecutor(peers, nil, downloader, metrics, 1)
	record := executor.Execute(context.Background(), ExecutionRequest{
		RequestID:      "fallback-1",
		Strategy:       Wayfinder,
		Image:          "image.bin",
		ClientLocality: localityFor("client"),
	})
	if !record.Success {
		t.Fatalf("expected fallback transfer to succeed: %+v", record)
	}
	if len(record.Attempts) != 2 || !record.Fallback {
		t.Fatalf("expected one fallback attempt, record=%+v", record)
	}
	summary := metrics.Summary()
	if summary.FallbackCount != 1 || summary.TransferFailures != 1 {
		t.Fatalf("unexpected fallback metrics: %+v", summary)
	}
}

func TestTransferMetricsSummarizeFailuresAndP95(t *testing.T) {
	metrics := NewTransferMetrics()
	metrics.RecordSelection("peer-0")
	metrics.RecordSelection("peer-1")
	metrics.RecordFallback()
	for i, duration := range []time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond, 4 * time.Millisecond} {
		metrics.RecordAttempt(DownloadResult{
			Duration:   duration,
			DurationMs: float64(duration.Microseconds()) / 1000.0,
			Bytes:      int64(100 + i),
			Success:    i != 3,
		})
	}
	summary := metrics.Summary()
	if summary.Transfers != 4 || summary.TransferFailures != 1 || summary.FallbackCount != 1 {
		t.Fatalf("unexpected summary counts: %+v", summary)
	}
	if summary.TotalTransferTimeMs != 10 || summary.AverageTransferTimeMs != 2.5 || summary.P95TransferTimeMs != 4 {
		t.Fatalf("unexpected duration summary: %+v", summary)
	}
	if summary.PeerSelectionCount["peer-0"] != 1 || summary.PeerSelectionCount["peer-1"] != 1 {
		t.Fatalf("unexpected selection counts: %+v", summary.PeerSelectionCount)
	}
}

func TestRunBenchmarkWritesJSONAndCSV(t *testing.T) {
	imagePath, _ := writeTestImage(t, 32*1024)
	outputDir := t.TempDir()
	jsonPath := filepath.Join(outputDir, "benchmark.json")
	csvPath := filepath.Join(outputDir, "benchmark.csv")
	report, err := RunBenchmark(context.Background(), BenchmarkConfig{
		ImageFile:                imagePath,
		PeerCount:                2,
		RequestsPerStrategy:      2,
		Workers:                  2,
		RequestTimeout:           5 * time.Second,
		MaxConcurrentTransfers:   2,
		BandwidthBytesPerSecond:  0,
		OverloadedPeer:           -1,
		OverloadedMaxConcurrent:  1,
		OverloadedBandwidthBytes: 0,
		UnavailablePeer:          -1,
		SelectedFailurePeer:      -1,
		BaseRTTMs:                1,
		RTTStepMs:                1,
		CPUPercent:               10,
		MemoryPercent:            10,
		OverloadedCPUPercent:     10,
		OverloadedMemoryPercent:  10,
		OutputJSON:               jsonPath,
		OutputCSV:                csvPath,
	})
	if err != nil {
		t.Fatalf("RunBenchmark() error = %v", err)
	}
	if len(report.Summaries) != 3 || len(report.Records) != 6 {
		t.Fatalf("unexpected report size: summaries=%d records=%d", len(report.Summaries), len(report.Records))
	}
	if _, err := os.Stat(jsonPath); err != nil {
		t.Fatalf("JSON report missing: %v", err)
	}
	if _, err := os.Stat(csvPath); err != nil {
		t.Fatalf("CSV report missing: %v", err)
	}
	data, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("read JSON report: %v", err)
	}
	var decoded BenchmarkReport
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode JSON report: %v", err)
	}
	if decoded.ImageSHA256 == "" {
		t.Fatal("JSON report did not contain image checksum")
	}
}

func localityFor(rack string) models.Locality {
	return models.Locality{Region: "local", Zone: "local-zone", Rack: rack}
}
