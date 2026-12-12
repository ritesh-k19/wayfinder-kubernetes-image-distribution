package transfer

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
)

type Strategy string

const (
	BaselineFirst  Strategy = "baseline-first"
	BaselineRandom Strategy = "baseline-random"
	Wayfinder      Strategy = "wayfinder"
)

// ExecutionRequest is one logical image-transfer request.
type ExecutionRequest struct {
	RequestID      string
	Strategy       Strategy
	Image          string
	ClientLocality models.Locality
}

// DecisionObserver receives the candidate set and scoring decision immediately
// before a transfer starts. It is optional and lets the dynamic experiment
// record the exact decision that produced the measured transfer.
type DecisionObserver func(request ExecutionRequest, candidates []RankedPeer, decision models.SelectionResult)

// Executor selects a peer, downloads the image, and falls back to remaining
// candidates when an actual HTTP transfer fails.
type Executor struct {
	Peers      []*Peer
	Engine     *scoring.Engine
	Downloader *Downloader
	Metrics    *TransferMetrics
	Observer   DecisionObserver
	randomMu   sync.Mutex
	random     *rand.Rand
}

func NewExecutor(peers []*Peer, engine *scoring.Engine, downloader *Downloader, metrics *TransferMetrics, seed int64) *Executor {
	if engine == nil {
		defaults := config.DefaultConfig()
		engine = scoring.NewEngine(defaults.Scoring)
	}
	if downloader == nil {
		downloader = NewDownloader(30 * time.Second)
	}
	if metrics == nil {
		metrics = NewTransferMetrics()
	}
	copyPeers := append([]*Peer(nil), peers...)
	return &Executor{
		Peers:      copyPeers,
		Engine:     engine,
		Downloader: downloader,
		Metrics:    metrics,
		random:     rand.New(rand.NewSource(seed)),
	}
}

// Execute performs selection and real HTTP transfer(s) for one request.
func (e *Executor) Execute(ctx context.Context, request ExecutionRequest) (record ExecutionRecord) {
	if ctx == nil {
		ctx = context.Background()
	}
	started := time.Now()
	record = ExecutionRecord{
		Strategy:  string(request.Strategy),
		RequestID: request.RequestID,
		Attempts:  make([]DownloadResult, 0, 2),
	}
	defer func() {
		record.TotalDurationMs = float64(time.Since(started).Microseconds()) / 1000.0
	}()
	if err := validateImage(request.Image); err != nil {
		record.Reason = err.Error()
		return record
	}
	if request.Strategy != BaselineFirst && request.Strategy != BaselineRandom && request.Strategy != Wayfinder {
		record.Reason = fmt.Sprintf("unknown transfer strategy %q", request.Strategy)
		return record
	}

	candidates, decision, registryFallback := e.candidates(request)
	if e.Observer != nil {
		e.Observer(request, candidates, decision)
	}
	if registryFallback || len(candidates) == 0 {
		record.RegistryFallback = true
		record.Reason = "no eligible peer available for selection"
		if decision.Reason != "" {
			record.Reason = decision.Reason
		}
		e.Metrics.RecordFallback()
		return record
	}

	record.SelectedPeer = candidates[0].Peer.ID
	e.Metrics.RecordSelection(record.SelectedPeer)
	for index, candidate := range candidates {
		if index > 0 {
			record.Fallback = true
			e.Metrics.RecordFallback()
		}
		attempt := e.Downloader.Download(ctx, candidate.Peer.ID, candidate.Peer.Endpoint)
		record.Attempts = append(record.Attempts, attempt)
		e.Metrics.RecordAttempt(attempt)
		if attempt.Success {
			record.Success = true
			return record
		}
		record.Reason = attempt.Error
	}
	if record.Reason == "" {
		record.Reason = "all selected peer transfer attempts failed"
	}
	return record
}

func (e *Executor) candidates(request ExecutionRequest) ([]RankedPeer, models.SelectionResult, bool) {
	if request.Strategy == Wayfinder {
		ranked, decision := RankWayfinder(e.Engine, e.Peers, request.Image, request.ClientLocality)
		if decision.IsRegistryFallback {
			return nil, decision, true
		}
		return ranked, decision, false
	}

	var available []*Peer
	if request.Strategy == BaselineRandom {
		e.randomMu.Lock()
		available = RankBaseline(e.Peers, "random", func(limit int) int { return e.random.Intn(limit) })
		e.randomMu.Unlock()
	} else {
		available = RankBaseline(e.Peers, "first", nil)
	}
	ranked := make([]RankedPeer, 0, len(available))
	for _, peer := range available {
		ranked = append(ranked, RankedPeer{Peer: peer})
	}
	return ranked, models.SelectionResult{}, false
}
