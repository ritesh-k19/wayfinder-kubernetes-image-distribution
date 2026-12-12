package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// ImagePath is the lightweight experiment endpoint. It represents a test
	// image payload; it is not an OCI registry or containerd endpoint.
	ImagePath            = "/image"
	defaultMaxConcurrent = 4
	streamChunkSize      = 64 * 1024
)

// ServerConfig configures one HTTP peer simulator.
type ServerConfig struct {
	Name                    string
	ImagePath               string
	ListenAddr              string
	MaxConcurrentTransfers  int
	BandwidthBytesPerSecond int64
}

// ServerStats is a point-in-time view of a peer's serving state. Active and
// max transfer counts include requests waiting for the capacity gate.
type ServerStats struct {
	Healthy            bool
	ActiveTransfers    int
	MaxActiveTransfers int
	CompletedTransfers int
	FailedTransfers    int
	BytesServed        int64
}

// Server is a small HTTP server that streams a local test image file. It
// intentionally models only transfer mechanics: no registry protocol, OCI
// metadata, CRI hook, or containerd integration.
type Server struct {
	name      string
	imagePath string
	imageSize int64
	imageSHA  string
	gate      chan struct{}
	bandwidth *tokenBucket

	healthy       atomic.Bool
	rejectImage   atomic.Bool
	responseDelay atomic.Int64
	active        atomic.Int64
	maxActive     atomic.Int64
	completed     atomic.Int64
	failed        atomic.Int64
	bytesServed   atomic.Int64

	mu          sync.Mutex
	bandwidthMu sync.RWMutex
	listener    net.Listener
	server      *http.Server
	started     bool
}

// NewServer validates the image file and constructs, but does not start, a peer.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.ImagePath == "" {
		return nil, fmt.Errorf("image path is required")
	}
	absPath, err := filepath.Abs(cfg.ImagePath)
	if err != nil {
		return nil, fmt.Errorf("resolve image path: %w", err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("stat image %q: %w", absPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("image path %q is not a regular file", absPath)
	}
	if cfg.MaxConcurrentTransfers <= 0 {
		cfg.MaxConcurrentTransfers = defaultMaxConcurrent
	}
	if cfg.BandwidthBytesPerSecond < 0 {
		return nil, fmt.Errorf("bandwidth bytes per second must be non-negative")
	}
	checksum, err := hashFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("hash image %q: %w", absPath, err)
	}
	if cfg.Name == "" {
		cfg.Name = "peer"
	}

	s := &Server{
		name:      cfg.Name,
		imagePath: absPath,
		imageSize: info.Size(),
		imageSHA:  checksum,
		gate:      make(chan struct{}, cfg.MaxConcurrentTransfers),
		bandwidth: newTokenBucket(cfg.BandwidthBytesPerSecond),
	}
	s.healthy.Store(true)
	s.server = &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           s,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      0,
		IdleTimeout:       30 * time.Second,
	}
	return s, nil
}

// Name returns the configured peer name.
func (s *Server) Name() string { return s.name }

// ImageSHA256 returns the checksum computed at server construction time.
func (s *Server) ImageSHA256() string { return s.imageSHA }

// ImageSize returns the image file size in bytes.
func (s *Server) ImageSize() int64 { return s.imageSize }

// Start binds the configured address and serves in the background. An empty
// or :0 address is useful for tests and benchmark runs because the OS chooses
// an ephemeral port.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return fmt.Errorf("peer %q is already started", s.name)
	}
	listenAddr := s.server.Addr
	if listenAddr == "" {
		listenAddr = ":0"
	}
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen for peer %q: %w", s.name, err)
	}
	s.listener = listener
	s.server.Addr = listener.Addr().String()
	s.started = true
	go func() {
		if serveErr := s.server.Serve(listener); serveErr != nil && serveErr != http.ErrServerClosed {
			s.failed.Add(1)
		}
	}()
	return nil
}

// Address returns the bound address, or the configured address before Start.
func (s *Server) Address() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.server.Addr
}

// URL returns a client-usable base URL for the server.
func (s *Server) URL() string {
	address := s.Address()
	if address == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// SetHealthy controls whether health probes and image requests are accepted.
func (s *Server) SetHealthy(healthy bool) { s.healthy.Store(healthy) }

// SetRejectImageRequests makes /image return 503 while leaving the peer
// discoverable/healthy. It models a selected peer failing at transfer time.
func (s *Server) SetRejectImageRequests(reject bool) { s.rejectImage.Store(reject) }

// SetResponseDelay adds a controlled server-side delay. This is an artificial
// experiment condition, not a claim about physical network latency.
func (s *Server) SetResponseDelay(delay time.Duration) {
	if delay < 0 {
		delay = 0
	}
	s.responseDelay.Store(int64(delay))
}

// SetBandwidthBytesPerSecond replaces the server-side rate limiter. Zero means
// unlimited; the limit is an artificial peer capacity condition.
func (s *Server) SetBandwidthBytesPerSecond(bytesPerSecond int64) {
	if bytesPerSecond < 0 {
		bytesPerSecond = 0
	}
	s.bandwidthMu.Lock()
	s.bandwidth = newTokenBucket(bytesPerSecond)
	s.bandwidthMu.Unlock()
}

func (s *Server) currentBandwidth() *tokenBucket {
	s.bandwidthMu.RLock()
	bandwidth := s.bandwidth
	s.bandwidthMu.RUnlock()
	return bandwidth
}

func (s *Server) currentGate() chan struct{} {
	s.bandwidthMu.RLock()
	gate := s.gate
	s.bandwidthMu.RUnlock()
	return gate
}

// SetMaxConcurrentTransfers changes the simultaneous-transfer capacity. It
// returns an error when transfers are in flight, because swapping the capacity
// gate underneath a running request would strand its token.
func (s *Server) SetMaxConcurrentTransfers(limit int) error {
	if limit <= 0 {
		return fmt.Errorf("max concurrent transfers must be greater than zero")
	}
	if s.active.Load() != 0 {
		return fmt.Errorf("cannot change capacity while %d transfer(s) are active", s.active.Load())
	}
	s.bandwidthMu.Lock()
	s.gate = make(chan struct{}, limit)
	s.bandwidthMu.Unlock()
	return nil
}

// MaxConcurrentTransfers reports the configured simultaneous-transfer capacity.
func (s *Server) MaxConcurrentTransfers() int {
	return cap(s.currentGate())
}

// ResponseDelay reports the configured artificial response delay.
func (s *Server) ResponseDelay() time.Duration {
	return time.Duration(s.responseDelay.Load())
}

// BandwidthBytesPerSecond reports the configured rate limit, or 0 when the
// server is unlimited.
func (s *Server) BandwidthBytesPerSecond() int64 {
	bucket := s.currentBandwidth()
	if bucket == nil {
		return 0
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	return int64(bucket.rate)
}

// Stats returns a concurrent-safe serving snapshot.
func (s *Server) Stats() ServerStats {
	active := int(s.active.Load())
	maxActive := int(s.maxActive.Load())
	return ServerStats{
		Healthy:            s.healthy.Load(),
		ActiveTransfers:    active,
		MaxActiveTransfers: maxActive,
		CompletedTransfers: int(s.completed.Load()),
		FailedTransfers:    int(s.failed.Load()),
		BytesServed:        s.bytesServed.Load(),
	}
}

// Close gracefully shuts down the HTTP server.
func (s *Server) Close(ctx context.Context) error {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if !started {
		return nil
	}
	// Health probes use the default HTTP transport, which may retain idle
	// keep-alive sockets. Disable them before graceful shutdown so benchmark
	// teardown cannot wait for the full shutdown timeout.
	s.server.SetKeepAlivesEnabled(false)
	return s.server.Shutdown(ctx)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if delay := time.Duration(s.responseDelay.Load()); delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-r.Context().Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		}
	}
	if r.URL.Path == "/healthz" {
		if !s.healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
		return
	}
	if r.URL.Path != ImagePath {
		http.NotFound(w, r)
		return
	}
	if !s.healthy.Load() {
		s.failed.Add(1)
		http.Error(w, "peer unavailable", http.StatusServiceUnavailable)
		return
	}
	if s.rejectImage.Load() {
		s.failed.Add(1)
		http.Error(w, "simulated image transfer failure", http.StatusServiceUnavailable)
		return
	}

	active := s.active.Add(1)
	updateMax(&s.maxActive, int(active))
	// The active-transfer decrement is registered first so it runs last, after
	// the capacity token is released. Code that waits for active == 0 can
	// therefore rely on no handler still holding a gate token.
	defer s.active.Add(-1)

	// Capture the gate so the release always happens on the same channel even
	// if the capacity is reconfigured concurrently.
	gate := s.currentGate()
	select {
	case gate <- struct{}{}:
	case <-r.Context().Done():
		s.failed.Add(1)
		return
	}
	defer func() { <-gate }()

	file, err := os.Open(s.imagePath)
	if err != nil {
		s.failed.Add(1)
		http.Error(w, "image unavailable", http.StatusInternalServerError)
		return
	}
	defer file.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", s.imageSize))
	w.Header().Set("X-Wayfinder-Image-SHA256", s.imageSHA)
	w.WriteHeader(http.StatusOK)

	buffer := make([]byte, streamChunkSize)
	for {
		n, readErr := file.Read(buffer)
		if n > 0 {
			if err := s.currentBandwidth().wait(r.Context(), n); err != nil {
				s.failed.Add(1)
				return
			}
			written, writeErr := w.Write(buffer[:n])
			s.bytesServed.Add(int64(written))
			if writeErr != nil {
				s.failed.Add(1)
				return
			}
			if written != n {
				s.failed.Add(1)
				return
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			s.failed.Add(1)
			return
		}
	}
	s.completed.Add(1)
}

func updateMax(max *atomic.Int64, value int) {
	for {
		old := max.Load()
		if int64(value) <= old {
			return
		}
		if max.CompareAndSwap(old, int64(value)) {
			return
		}
	}
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// tokenBucket is a small standard-library rate limiter used to model a
// constrained peer without pulling networking policy into the experiment.
type tokenBucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(bytesPerSecond int64) *tokenBucket {
	if bytesPerSecond <= 0 {
		return &tokenBucket{}
	}
	rate := float64(bytesPerSecond)
	// The burst is one stream chunk rather than a full second of data so that
	// an enabled rate limit is actually observable on small test images. A
	// one-second burst would let images smaller than the rate transfer
	// unthrottled and would hide the condition from the measurement.
	burst := float64(streamChunkSize)
	if burst > rate {
		burst = rate
	}
	return &tokenBucket{rate: rate, burst: burst, tokens: burst, last: time.Now()}
}

// wait blocks until amount bytes may be served.
//
// Tokens accumulate at the configured rate and are capped at the burst size so
// an idle server cannot bank unlimited credit. A single request may be larger
// than the burst cap, so a partially satisfied request carries its remaining
// deficit into the next iteration instead of waiting for the full amount to be
// available at once. Without that carry-over a chunk larger than the burst
// would never be satisfied and would block until the request timed out.
func (b *tokenBucket) wait(ctx context.Context, amount int) error {
	if b == nil || b.rate <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	remaining := float64(amount)
	for {
		b.mu.Lock()
		now := time.Now()
		elapsed := now.Sub(b.last).Seconds()
		if elapsed > 0 {
			b.tokens += elapsed * b.rate
			if b.tokens > b.burst {
				b.tokens = b.burst
			}
			b.last = now
		}
		if b.tokens >= remaining {
			b.tokens -= remaining
			b.mu.Unlock()
			return nil
		}
		// Spend everything available and wait for the rest.
		remaining -= b.tokens
		b.tokens = 0
		wait := time.Duration(remaining / b.rate * float64(time.Second))
		b.mu.Unlock()
		if wait <= 0 {
			wait = time.Millisecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return ctx.Err()
		}
	}
}
