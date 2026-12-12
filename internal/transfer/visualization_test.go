package transfer

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// findPython returns an interpreter that can import matplotlib, or "" when the
// environment cannot generate charts. The test skips rather than reporting a
// result it did not produce.
func findPython(t *testing.T) string {
	t.Helper()
	candidates := []string{"python", "python3"}
	if runtime.GOOS == "windows" {
		candidates = []string{"python", "python3", "py"}
	}
	for _, candidate := range candidates {
		path, err := exec.LookPath(candidate)
		if err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, path, "-c", "import matplotlib")
		err = cmd.Run()
		cancel()
		if err == nil {
			return path
		}
	}
	return ""
}

func TestPlotScriptGeneratesChartsFromRealResults(t *testing.T) {
	python := findPython(t)
	if python == "" {
		t.Skip("no python interpreter with matplotlib available; chart generation not verified")
	}
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "plot-experiment-results.py"))
	if err != nil {
		t.Fatalf("resolve plot script: %v", err)
	}
	if _, err := os.Stat(scriptPath); err != nil {
		t.Skipf("plot script not found at %s: %v", scriptPath, err)
	}

	imagePath, _ := writeTestImage(t, 128*1024)
	outDir := t.TempDir()
	jsonPath := filepath.Join(outDir, "dynamic-experiment.json")
	csvPath := filepath.Join(outDir, "dynamic-experiment.csv")
	plotDir := filepath.Join(outDir, "plots")

	cfg := DefaultDynamicExperimentConfig()
	cfg.ExperimentID = "plot-test"
	cfg.ImageFile = imagePath
	cfg.RequestsPerScenario = 2
	cfg.Concurrency = 1
	cfg.ScenarioDuration = 10 * time.Millisecond
	cfg.TelemetryInterval = 5 * time.Millisecond
	cfg.DegradedBandwidth = 64 * 1024
	cfg.OutputJSON = jsonPath
	cfg.OutputCSV = csvPath
	if _, err := RunDynamicExperiment(context.Background(), cfg); err != nil {
		t.Fatalf("RunDynamicExperiment() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, scriptPath, "--json", jsonPath, "--csv", csvPath, "--outdir", plotDir)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("plot script failed: %v\n%s", err, output)
	}

	expected := []string{
		"transfer-time-comparison.png",
		"peer-selection-over-time.png",
		"peer-score-over-time.png",
		"failures-and-fallbacks.png",
		"summary.md",
	}
	for _, name := range expected {
		path := filepath.Join(plotDir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("expected chart %s was not generated: %v", name, err)
		}
		if info.Size() == 0 {
			t.Fatalf("chart %s is empty", name)
		}
	}

	// The summary must be derived from the report, not from constants.
	summary, err := os.ReadFile(filepath.Join(plotDir, "summary.md"))
	if err != nil {
		t.Fatalf("read summary: %v", err)
	}
	text := string(summary)
	if !strings.Contains(text, cfg.ExperimentID) {
		t.Fatalf("summary does not mention experiment id %q:\n%s", cfg.ExperimentID, text)
	}
	if !strings.Contains(text, reportSHA(t, jsonPath)) {
		t.Fatal("summary does not contain the measured image checksum")
	}
	for _, scenario := range []string{"initial", "selected-peer-failure", "high-packet-loss", "bandwidth-degradation", "high-cpu-load", "recovery"} {
		if !strings.Contains(text, scenario) {
			t.Fatalf("summary does not mention scenario %q", scenario)
		}
	}
}

func TestPlotScriptRejectsIncompleteResults(t *testing.T) {
	python := findPython(t)
	if python == "" {
		t.Skip("no python interpreter with matplotlib available")
	}
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "plot-experiment-results.py"))
	if err != nil {
		t.Fatalf("resolve plot script: %v", err)
	}
	if _, err := os.Stat(scriptPath); err != nil {
		t.Skipf("plot script not found: %v", err)
	}

	dir := t.TempDir()
	// A JSON report without any records must not produce invented charts.
	emptyJSON := filepath.Join(dir, "empty.json")
	emptyCSV := filepath.Join(dir, "empty.csv")
	if err := WriteDynamicJSONReport(emptyJSON, DynamicExperimentReport{ExperimentID: "empty"}); err != nil {
		t.Fatalf("write JSON: %v", err)
	}
	if err := WriteDynamicCSVReport(emptyCSV, nil); err != nil {
		t.Fatalf("write CSV: %v", err)
	}
	plotDir := filepath.Join(dir, "plots")

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, scriptPath, "--json", emptyJSON, "--csv", emptyCSV, "--outdir", plotDir)
	if err := cmd.Run(); err == nil {
		t.Fatal("plot script should fail when there are no decision rows")
	}
	if _, err := os.Stat(plotDir); err == nil {
		entries, _ := os.ReadDir(plotDir)
		if len(entries) > 0 {
			t.Fatalf("plot script wrote %d files for an empty report", len(entries))
		}
	}
}

// reportSHA extracts the image checksum recorded by the experiment so the
// visualization test can prove the summary is data-driven.
func reportSHA(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report DynamicExperimentReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	return report.ImageSHA256
}
