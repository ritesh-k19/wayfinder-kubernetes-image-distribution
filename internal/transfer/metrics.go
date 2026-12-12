package transfer

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
)

// TransferSummary is the aggregate result for one benchmark strategy.
type TransferSummary struct {
	Transfers             int            `json:"transfers"`
	SuccessfulTransfers   int            `json:"successful_transfers"`
	TransferFailures      int            `json:"transfer_failures"`
	TotalTransferTimeMs   float64        `json:"total_transfer_time_ms"`
	AverageTransferTimeMs float64        `json:"average_transfer_time_ms"`
	P95TransferTimeMs     float64        `json:"p95_transfer_time_ms"`
	BytesTransferred      int64          `json:"bytes_transferred"`
	PeerSelectionCount    map[string]int `json:"peer_selection_count"`
	FallbackCount         int            `json:"fallback_count"`
}

// TransferMetrics is safe to update from concurrent benchmark workers.
type TransferMetrics struct {
	mu            sync.Mutex
	transfers     int
	successes     int
	failures      int
	totalDuration time.Duration
	durations     []time.Duration
	bytes         int64
	selections    map[string]int
	fallbacks     int
}

func NewTransferMetrics() *TransferMetrics {
	return &TransferMetrics{selections: make(map[string]int)}
}

func (m *TransferMetrics) RecordSelection(peerID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.selections[peerID]++
}

func (m *TransferMetrics) RecordFallback() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fallbacks++
}

func (m *TransferMetrics) RecordAttempt(result DownloadResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.transfers++
	m.totalDuration += result.Duration
	m.durations = append(m.durations, result.Duration)
	m.bytes += result.Bytes
	if result.Success {
		m.successes++
	} else {
		m.failures++
	}
}

func (m *TransferMetrics) Summary() TransferSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	summary := TransferSummary{
		Transfers:           m.transfers,
		SuccessfulTransfers: m.successes,
		TransferFailures:    m.failures,
		BytesTransferred:    m.bytes,
		PeerSelectionCount:  cloneCounts(m.selections),
		FallbackCount:       m.fallbacks,
		TotalTransferTimeMs: float64(m.totalDuration.Microseconds()) / 1000.0,
	}
	if len(m.durations) > 0 {
		summary.AverageTransferTimeMs = summary.TotalTransferTimeMs / float64(len(m.durations))
		sorted := append([]time.Duration(nil), m.durations...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		index := int(float64(len(sorted))*0.95+0.999999) - 1
		if index < 0 {
			index = 0
		}
		if index >= len(sorted) {
			index = len(sorted) - 1
		}
		summary.P95TransferTimeMs = float64(sorted[index].Microseconds()) / 1000.0
	}
	return summary
}

func cloneCounts(input map[string]int) map[string]int {
	output := make(map[string]int, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

// ExecutionRecord stores one logical request and all of its download attempts.
type ExecutionRecord struct {
	Strategy         string           `json:"strategy"`
	RequestID        string           `json:"request_id"`
	SelectedPeer     string           `json:"selected_peer,omitempty"`
	Fallback         bool             `json:"fallback"`
	RegistryFallback bool             `json:"registry_fallback"`
	Success          bool             `json:"success"`
	Reason           string           `json:"reason,omitempty"`
	TotalDurationMs  float64          `json:"total_duration_ms"`
	Attempts         []DownloadResult `json:"attempts"`
}

// BenchmarkReport is the durable JSON artifact produced by the benchmark.
type BenchmarkReport struct {
	GeneratedAt         time.Time                  `json:"generated_at"`
	ImageFile           string                     `json:"image_file"`
	ImageSizeBytes      int64                      `json:"image_size_bytes"`
	ImageSHA256         string                     `json:"image_sha256"`
	RequestsPerStrategy int                        `json:"requests_per_strategy"`
	Workers             int                        `json:"workers"`
	Strategies          []string                   `json:"strategies"`
	Summaries           map[string]TransferSummary `json:"summaries"`
	Records             []ExecutionRecord          `json:"records"`
}

func WriteJSONReport(path string, report BenchmarkReport) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create report directory: %w", err)
	}
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create JSON report: %w", err)
	}
	defer file.Close()
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		return fmt.Errorf("write JSON report: %w", err)
	}
	return nil
}

func WriteCSVReport(path string, records []ExecutionRecord) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create CSV directory: %w", err)
	}
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create CSV report: %w", err)
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	header := []string{"strategy", "request_id", "total_duration_ms", "attempt", "peer_id", "success", "fallback", "duration_ms", "bytes_transferred", "http_status", "error"}
	if err := writer.Write(header); err != nil {
		return fmt.Errorf("write CSV header: %w", err)
	}
	for _, record := range records {
		for attemptIndex, attempt := range record.Attempts {
			fallback := strconv.FormatBool(record.Fallback || record.RegistryFallback || attemptIndex > 0)
			row := []string{
				record.Strategy,
				record.RequestID,
				strconv.FormatFloat(record.TotalDurationMs, 'f', 3, 64),
				strconv.Itoa(attemptIndex + 1),
				attempt.PeerID,
				strconv.FormatBool(attempt.Success),
				fallback,
				strconv.FormatFloat(attempt.DurationMs, 'f', 3, 64),
				strconv.FormatInt(attempt.Bytes, 10),
				strconv.Itoa(attempt.HTTPStatus),
				attempt.Error,
			}
			if err := writer.Write(row); err != nil {
				return fmt.Errorf("write CSV row: %w", err)
			}
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return fmt.Errorf("flush CSV report: %w", err)
	}
	return nil
}
