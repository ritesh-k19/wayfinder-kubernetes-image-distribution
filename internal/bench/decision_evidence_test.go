package bench

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wayfinder/internal/models"
	"wayfinder/internal/transfer"
)

// evidenceRun runs a small benchmark and returns the parsed CSV rows plus the
// report, so both output formats can be checked.
func evidenceRun(t *testing.T, scenarios []string, requests, concurrency int) (Report, []map[string]string) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.ExperimentID = "decision-evidence"
	cfg.ImageFile = writeTestImage(t, 96*1024)
	cfg.Requests = requests
	cfg.Concurrency = concurrency
	cfg.SettleDelay = 5 * time.Millisecond
	cfg.RequestTimeout = 30 * time.Second
	cfg.DegradedLatency = 40 * time.Millisecond
	cfg.Scenarios = scenarios
	dir := t.TempDir()
	cfg.OutputJSON = filepath.Join(dir, "benchmark.json")
	cfg.OutputCSV = filepath.Join(dir, "benchmark.csv")

	report, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	file, err := os.Open(cfg.OutputCSV)
	if err != nil {
		t.Fatalf("open CSV: %v", err)
	}
	defer file.Close()
	parsed, err := csv.NewReader(file).ReadAll()
	if err != nil {
		t.Fatalf("CSV not valid: %v", err)
	}
	if len(parsed) < 2 {
		t.Fatalf("CSV has %d rows, want data", len(parsed))
	}
	header := parsed[0]
	index := make(map[string]int, len(header))
	for i, name := range header {
		index[name] = i
	}
	rows := make([]map[string]string, 0, len(parsed)-1)
	for _, record := range parsed[1:] {
		row := make(map[string]string, len(header))
		for name, position := range index {
			row[name] = record[position]
		}
		rows = append(rows, row)
	}
	return report, rows
}

func TestDecisionEvidenceCapturedForEveryWayfinderRequest(t *testing.T) {
	_, rows := evidenceRun(t, []string{ScenarioLatencySkew, ScenarioEqualPeers}, 6, 3)

	wayfinderRows := 0
	for _, row := range rows {
		if row["strategy"] != string(transfer.Wayfinder) {
			continue
		}
		wayfinderRows++

		if row["request_id"] == "" {
			t.Fatal("wayfinder row has no request_id")
		}
		if row["selection_reason"] == "" {
			t.Errorf("%s: selection_reason is empty", row["request_id"])
		}
		if row["candidate_scores_json"] == "" {
			t.Fatalf("%s: candidate_scores_json is empty", row["request_id"])
		}

		// The captured score must be a real, finite value.
		var selectedScore float64
		if err := json.Unmarshal([]byte(row["selected_score"]), &selectedScore); err != nil {
			t.Fatalf("%s: selected_score %q is not a number", row["request_id"], row["selected_score"])
		}
		if selectedScore == 0 {
			t.Errorf("%s: selected_score is zero", row["request_id"])
		}

		// Candidate scores must deserialize into the real engine type and
		// cover every peer in the scenario.
		var candidates []models.ScoreBreakdown
		if err := json.Unmarshal([]byte(row["candidate_scores_json"]), &candidates); err != nil {
			t.Fatalf("%s: candidate_scores_json is not valid: %v", row["request_id"], err)
		}
		if len(candidates) < 2 {
			t.Fatalf("%s: only %d candidate scores recorded", row["request_id"], len(candidates))
		}
		peers := make(map[string]bool, len(candidates))
		for _, candidate := range candidates {
			peers[candidate.PeerID] = true
			if candidate.PeerID == "" {
				t.Errorf("%s: candidate has an empty peer id", row["request_id"])
			}
			if !candidate.Eligible {
				t.Errorf("%s: candidate %s is ineligible: %s",
					row["request_id"], candidate.PeerID, candidate.IneligibilityReason)
			}
		}
		if !peers[row["selected_peer"]] {
			t.Errorf("%s: selected peer %q is not among the recorded candidates %v",
				row["request_id"], row["selected_peer"], peers)
		}

		// The selected peer must hold the lowest recorded score, which proves
		// the evidence is the real decision rather than a reconstruction.
		var selected models.ScoreBreakdown
		for _, candidate := range candidates {
			if candidate.PeerID == row["selected_peer"] {
				selected = candidate
			}
		}
		for _, candidate := range candidates {
			if candidate.TotalScore < selected.TotalScore {
				t.Errorf("%s: %s scored %v which is lower than the selected %s at %v",
					row["request_id"], candidate.PeerID, candidate.TotalScore, selected.PeerID, selected.TotalScore)
			}
		}
		if diff := selected.TotalScore - selectedScore; diff > 0.000001 || diff < -0.000001 {
			t.Errorf("%s: selected_score %v does not match the winning candidate score %v",
				row["request_id"], selectedScore, selected.TotalScore)
		}
		// The engine builds its explanation on SelectionResult.Reason, not on
		// the per-candidate breakdown, so selection_reason is the field that
		// must carry it.
		if !strings.Contains(row["selection_reason"], "peer selection score") {
			t.Errorf("%s: selection_reason %q does not look like an engine explanation",
				row["request_id"], row["selection_reason"])
		}
	}
	if wayfinderRows == 0 {
		t.Fatal("no wayfinder rows were produced")
	}
	if want := 2 * 6; wayfinderRows != want {
		t.Fatalf("wayfinder rows = %d, want %d", wayfinderRows, want)
	}
}

func TestDecisionEvidenceIsCorrelatedToTheCorrectRequest(t *testing.T) {
	// Concurrency must not mix decisions between requests: every request ID
	// must map to exactly one decision, and the decision must belong to the
	// scenario the request ran in.
	_, rows := evidenceRun(t, []string{ScenarioLatencySkew, ScenarioBandwidthSkew}, 8, 4)

	byRequest := make(map[string]map[string]string)
	for _, row := range rows {
		if row["strategy"] != string(transfer.Wayfinder) {
			continue
		}
		if previous, exists := byRequest[row["request_id"]]; exists {
			t.Fatalf("request %s appeared twice with different evidence: %q and %q",
				row["request_id"], previous["selected_peer"], row["selected_peer"])
		}
		byRequest[row["request_id"]] = row
	}
	if len(byRequest) != 2*8 {
		t.Fatalf("captured %d unique wayfinder requests, want %d", len(byRequest), 2*8)
	}

	for requestID, row := range byRequest {
		// The request ID encodes its scenario, so the evidence must match it.
		var wantScenario string
		switch {
		case len(requestID) > len(ScenarioLatencySkew) && requestID[:len(ScenarioLatencySkew)] == ScenarioLatencySkew:
			wantScenario = ScenarioLatencySkew
		case len(requestID) > len(ScenarioBandwidthSkew) && requestID[:len(ScenarioBandwidthSkew)] == ScenarioBandwidthSkew:
			wantScenario = ScenarioBandwidthSkew
		default:
			t.Fatalf("request %q does not encode a known scenario", requestID)
		}
		if row["scenario"] != wantScenario {
			t.Fatalf("request %s is recorded under scenario %q, want %q",
				requestID, row["scenario"], wantScenario)
		}
	}
}

func TestDecisionEvidenceIsAbsentForBaselineStrategies(t *testing.T) {
	// Baselines make no scoring decision, so their evidence must stay empty
	// rather than being synthesized.
	_, rows := evidenceRun(t, []string{ScenarioLatencySkew}, 4, 1)
	baselineSeen := false
	for _, row := range rows {
		if row["strategy"] == string(transfer.BaselineFirst) {
			baselineSeen = true
			if row["candidate_scores_json"] != "" {
				t.Errorf("%s: baseline row carries candidate scores", row["request_id"])
			}
			if row["selection_reason"] != "" {
				t.Errorf("%s: baseline row carries a scoring reason %q", row["request_id"], row["selection_reason"])
			}
			if row["selected_score"] != "0.000000" {
				t.Errorf("%s: baseline row selected_score = %q, want 0", row["request_id"], row["selected_score"])
			}
		}
	}
	if !baselineSeen {
		t.Fatal("no baseline rows were produced")
	}
}

func TestDecisionEvidenceAppearsInCSVAndJSON(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ExperimentID = "decision-evidence-formats"
	cfg.ImageFile = writeTestImage(t, 96*1024)
	cfg.Requests = 2
	cfg.Concurrency = 2
	cfg.SettleDelay = 5 * time.Millisecond
	cfg.Scenarios = []string{ScenarioLatencySkew}
	dir := t.TempDir()
	cfg.OutputJSON = filepath.Join(dir, "benchmark.json")
	cfg.OutputCSV = filepath.Join(dir, "benchmark.csv")

	report, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	// The JSON report must carry the per-request records with the evidence.
	raw, err := os.ReadFile(cfg.OutputJSON)
	if err != nil {
		t.Fatalf("read JSON: %v", err)
	}
	var decoded Report
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("JSON not valid: %v", err)
	}
	if len(decoded.Records) != report.Summary.TotalRequests {
		t.Fatalf("JSON records = %d, want %d", len(decoded.Records), report.Summary.TotalRequests)
	}
	jsonEvidence := 0
	for _, record := range decoded.Records {
		if record.Strategy != string(transfer.Wayfinder) {
			continue
		}
		jsonEvidence++
		if record.SelectionReason == "" || record.SelectedScore == 0 {
			t.Errorf("%s: JSON record is missing decision evidence", record.RequestID)
		}
		if record.CandidateScoresJSON == "" {
			t.Errorf("%s: JSON record is missing candidate scores", record.RequestID)
			continue
		}
		var candidates []models.ScoreBreakdown
		if err := json.Unmarshal([]byte(record.CandidateScoresJSON), &candidates); err != nil {
			t.Errorf("%s: JSON candidate scores are not valid: %v", record.RequestID, err)
		}
	}
	if jsonEvidence == 0 {
		t.Fatal("no wayfinder evidence found in the JSON records")
	}

	// The CSV header must retain all pre-existing columns and add the new ones.
	file, err := os.Open(cfg.OutputCSV)
	if err != nil {
		t.Fatalf("open CSV: %v", err)
	}
	defer file.Close()
	records, err := csv.NewReader(file).ReadAll()
	if err != nil {
		t.Fatalf("CSV not valid: %v", err)
	}
	header := records[0]
	required := []string{
		"timestamp", "experiment_id", "scenario", "condition_kind", "strategy",
		"request_id", "image", "image_size_bytes", "image_sha256", "selected_peer",
		"fallback", "registry_fallback", "success", "duration_ms",
		"bytes_transferred", "attempts", "failed_attempts", "failure_reason",
		"selected_score", "selection_reason", "candidate_scores_json",
	}
	index := make(map[string]int, len(header))
	for i, name := range header {
		index[name] = i
	}
	for _, name := range required {
		if _, ok := index[name]; !ok {
			t.Fatalf("CSV header missing %q: %v", name, header)
		}
	}
	// The pre-existing order must be unchanged.
	expectedPrefix := []string{
		"timestamp", "experiment_id", "scenario", "condition_kind", "condition_source",
		"strategy", "request_id", "image", "image_size_bytes", "image_sha256",
		"requests_per_strategy", "concurrency", "selected_peer", "attempt_peer",
		"fallback", "registry_fallback", "success", "duration_ms",
		"attempt_duration_ms", "attempt_success", "bytes_transferred",
		"attempts", "failed_attempts", "failure_reason",
	}
	if len(header) != len(expectedPrefix)+3 {
		t.Fatalf("CSV has %d columns, want %d", len(header), len(expectedPrefix)+3)
	}
	for i, name := range expectedPrefix {
		if header[i] != name {
			t.Errorf("column %d = %q, want %q; existing columns must keep their position", i, header[i], name)
		}
	}
}

func TestDecisionStoreIsConcurrencySafe(t *testing.T) {
	store := newDecisionStore(8)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				id := string(rune('a'+worker)) + "-" + string(rune('0'+i%10))
				store.put(id, decisionEvidence{SelectedPeer: "peer", SelectedScore: float64(i)})
				store.get(id)
				store.size()
			}
		}(worker)
	}
	wg.Wait()
	if store.size() != 80 {
		t.Fatalf("store size = %d, want 80 unique ids", store.size())
	}
	// A nil store must be safe so callers need no nil checks.
	var nilStore *decisionStore
	nilStore.put("x", decisionEvidence{})
	if _, ok := nilStore.get("x"); ok {
		t.Fatal("nil store returned an entry")
	}
	if nilStore.size() != 0 {
		t.Fatal("nil store reported a size")
	}
	if newDecisionStore(-1) == nil {
		t.Fatal("newDecisionStore returned nil for a negative capacity")
	}
}
