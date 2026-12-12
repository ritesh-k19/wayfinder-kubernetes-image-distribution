// Package observability provides a small, dependency-free Prometheus-compatible
// metrics registry.
//
// It intentionally implements only the subset of the Prometheus text exposition
// format (version 0.0.4) that Wayfinder needs: counters, gauges, and
// histograms. Pulling in a full client library would add a large dependency
// tree to a project whose only third-party requirements are client-go, so the
// registry is implemented directly against the standard library.
//
// The registry is safe for concurrent use.
package observability

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// ContentType is the Prometheus text exposition format media type.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// Metric type names as they appear in the "# TYPE" line.
const (
	TypeCounter   = "counter"
	TypeGauge     = "gauge"
	TypeHistogram = "histogram"
)

// DefaultBuckets are latency-oriented histogram buckets in seconds. They are
// sized for local HTTP transfers rather than cluster-scale requests.
var DefaultBuckets = []float64{
	0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

var (
	validNameRE = func(s string) bool {
		if s == "" {
			return false
		}
		for i, r := range s {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_', r == ':':
			case r >= '0' && r <= '9' && i > 0:
			default:
				return false
			}
		}
		return true
	}
)

func validateName(name string) error {
	if !validNameRE(name) {
		return fmt.Errorf("invalid metric name %q", name)
	}
	return nil
}

// validateLabels rejects duplicate and empty label names. An empty label name
// list is allowed.
func validateLabels(name string, labelNames []string) error {
	seen := make(map[string]struct{}, len(labelNames))
	for _, label := range labelNames {
		if label == "" {
			return fmt.Errorf("metric %q has an empty label name", name)
		}
		if !validNameRE(label) {
			return fmt.Errorf("metric %q has an invalid label name %q", name, label)
		}
		if _, duplicate := seen[label]; duplicate {
			return fmt.Errorf("metric %q has a duplicate label name %q", name, label)
		}
		seen[label] = struct{}{}
	}
	return nil
}

// family is one metric family: a name, help text, type, and label sets.
type family struct {
	name       string
	help       string
	metricType string
	labelNames []string
	buckets    []float64

	// values is keyed by the canonical rendering of the sorted label set.
	values map[string]*series
	// order preserves first-seen label sets so output is stable and easy to
	// read even though Prometheus does not require a specific order.
	order []string
}

type series struct {
	labels  []string // label name/value pairs in registration order
	counter float64
	gauge   float64
	counts  []uint64
	sum     float64
	count   uint64
	isHist  bool
}

// Registry holds metric families and renders them for a scrape.
type Registry struct {
	mu       sync.RWMutex
	families map[string]*family
	names    []string
}

// NewRegistry creates an empty registry.
func NewRegistry() *Registry {
	return &Registry{families: make(map[string]*family)}
}

// CounterVec is a monotonically increasing labelled counter family.
type CounterVec struct {
	family *family
	reg    *Registry
}

// GaugeVec is a labelled gauge family.
type GaugeVec struct {
	family *family
	reg    *Registry
}

// HistogramVec is a labelled histogram family with fixed buckets.
type HistogramVec struct {
	family *family
	reg    *Registry
}

func (r *Registry) register(name, help, metricType string, labelNames []string, buckets []float64) (*family, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	if help == "" {
		return nil, fmt.Errorf("metric %q needs a help string", name)
	}
	if err := validateLabels(name, labelNames); err != nil {
		return nil, err
	}
	if metricType == TypeHistogram {
		if len(buckets) == 0 {
			return nil, fmt.Errorf("histogram %q needs at least one bucket", name)
		}
		for i := 1; i < len(buckets); i++ {
			if buckets[i] <= buckets[i-1] {
				return nil, fmt.Errorf("histogram %q buckets must be strictly increasing", name)
			}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.families[name]; exists {
		return nil, fmt.Errorf("metric %q is already registered", name)
	}
	created := &family{
		name:       name,
		help:       help,
		metricType: metricType,
		labelNames: append([]string(nil), labelNames...),
		buckets:    append([]float64(nil), buckets...),
		values:     make(map[string]*series),
	}
	r.families[name] = created
	r.names = append(r.names, name)
	sort.Strings(r.names)
	return created, nil
}

// Counter registers a counter family. Registering the same name twice returns
// an error, which surfaces configuration mistakes early.
func (r *Registry) Counter(name, help string, labelNames ...string) (*CounterVec, error) {
	f, err := r.register(name, help, TypeCounter, labelNames, nil)
	if err != nil {
		return nil, err
	}
	return &CounterVec{family: f, reg: r}, nil
}

// Gauge registers a gauge family.
func (r *Registry) Gauge(name, help string, labelNames ...string) (*GaugeVec, error) {
	f, err := r.register(name, help, TypeGauge, labelNames, nil)
	if err != nil {
		return nil, err
	}
	return &GaugeVec{family: f, reg: r}, nil
}

// Histogram registers a histogram family with the supplied upper bounds.
func (r *Registry) Histogram(name, help string, buckets []float64, labelNames ...string) (*HistogramVec, error) {
	if len(buckets) == 0 {
		buckets = DefaultBuckets
	}
	f, err := r.register(name, help, TypeHistogram, labelNames, buckets)
	if err != nil {
		return nil, err
	}
	return &HistogramVec{family: f, reg: r}, nil
}

// labelKey builds a canonical key and the sorted label pairs for a call.
func (f *family) labelKey(values []string) (string, []string, error) {
	if len(values) != len(f.labelNames) {
		return "", nil, fmt.Errorf("metric %q expects %d label values, got %d", f.name, len(f.labelNames), len(values))
	}
	pairs := make([]string, 0, len(f.labelNames)*2)
	parts := make([]string, 0, len(f.labelNames))
	for i, name := range f.labelNames {
		pairs = append(pairs, name, values[i])
		parts = append(parts, name+"="+values[i])
	}
	return strings.Join(parts, "\x00"), pairs, nil
}

func (f *family) get(key string, pairs []string) *series {
	if existing, ok := f.values[key]; ok {
		return existing
	}
	created := &series{labels: pairs}
	if f.metricType == TypeHistogram {
		created.isHist = true
		created.counts = make([]uint64, len(f.buckets))
	}
	f.values[key] = created
	f.order = append(f.order, key)
	return created
}

// Inc adds one to the counter identified by the label values.
func (c *CounterVec) Inc(labelValues ...string) {
	c.Add(1, labelValues...)
}

// Add increases the counter. Negative values are rejected because Prometheus
// counters must be monotonic.
func (c *CounterVec) Add(delta float64, labelValues ...string) {
	if c == nil {
		return
	}
	if delta < 0 {
		return
	}
	key, pairs, err := c.family.labelKey(labelValues)
	if err != nil {
		return
	}
	c.reg.mu.Lock()
	defer c.reg.mu.Unlock()
	c.family.get(key, pairs).counter += delta
}

// Set assigns the gauge value.
func (g *GaugeVec) Set(value float64, labelValues ...string) {
	if g == nil {
		return
	}
	key, pairs, err := g.family.labelKey(labelValues)
	if err != nil {
		return
	}
	g.reg.mu.Lock()
	defer g.reg.mu.Unlock()
	g.family.get(key, pairs).gauge = value
}

// Delete removes a label set, which is useful for peers that disappear.
func (g *GaugeVec) Delete(labelValues ...string) {
	if g == nil {
		return
	}
	key, _, err := g.family.labelKey(labelValues)
	if err != nil {
		return
	}
	g.reg.mu.Lock()
	defer g.reg.mu.Unlock()
	delete(g.family.values, key)
	for i, existing := range g.family.order {
		if existing == key {
			g.family.order = append(g.family.order[:i], g.family.order[i+1:]...)
			break
		}
	}
}

// Observe records a value in the histogram.
func (h *HistogramVec) Observe(value float64, labelValues ...string) {
	if h == nil {
		return
	}
	if math.IsNaN(value) {
		return
	}
	key, pairs, err := h.family.labelKey(labelValues)
	if err != nil {
		return
	}
	h.reg.mu.Lock()
	defer h.reg.mu.Unlock()
	s := h.family.get(key, pairs)
	s.sum += value
	s.count++
	for i, bound := range h.family.buckets {
		if value <= bound {
			s.counts[i]++
		}
	}
}

// Delete removes a label set from a histogram family.
func (h *HistogramVec) Delete(labelValues ...string) {
	if h == nil {
		return
	}
	key, _, err := h.family.labelKey(labelValues)
	if err != nil {
		return
	}
	h.reg.mu.Lock()
	defer h.reg.mu.Unlock()
	delete(h.family.values, key)
	for i, existing := range h.family.order {
		if existing == key {
			h.family.order = append(h.family.order[:i], h.family.order[i+1:]...)
			break
		}
	}
}

func escapeLabelValue(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return replacer.Replace(value)
}

func renderLabels(pairs []string, extra ...string) string {
	all := make([]string, 0, len(pairs)/2+len(extra)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		all = append(all, fmt.Sprintf("%s=%q", pairs[i], escapeLabelValue(pairs[i+1])))
	}
	for i := 0; i+1 < len(extra); i += 2 {
		all = append(all, fmt.Sprintf("%s=%q", extra[i], escapeLabelValue(extra[i+1])))
	}
	if len(all) == 0 {
		return ""
	}
	return "{" + strings.Join(all, ",") + "}"
}

func formatFloat(value float64) string {
	if math.IsInf(value, 1) {
		return "+Inf"
	}
	if math.IsInf(value, -1) {
		return "-Inf"
	}
	if math.IsNaN(value) {
		return "NaN"
	}
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// WriteText renders the registry in the Prometheus text exposition format.
func (r *Registry) WriteText(w io.Writer) error {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	var builder strings.Builder
	for _, name := range r.names {
		f := r.families[name]
		fmt.Fprintf(&builder, "# HELP %s %s\n", f.name, f.help)
		fmt.Fprintf(&builder, "# TYPE %s %s\n", f.name, f.metricType)
		for _, key := range f.order {
			s := f.values[key]
			switch f.metricType {
			case TypeCounter:
				fmt.Fprintf(&builder, "%s%s %s\n", f.name, renderLabels(s.labels), formatFloat(s.counter))
			case TypeGauge:
				fmt.Fprintf(&builder, "%s%s %s\n", f.name, renderLabels(s.labels), formatFloat(s.gauge))
			case TypeHistogram:
				// Observe already increments every bucket whose upper bound
				// the value falls under, so counts are cumulative.
				for i, bound := range f.buckets {
					fmt.Fprintf(&builder, "%s_bucket%s %d\n", f.name,
						renderLabels(s.labels, "le", formatFloat(bound)), s.counts[i])
				}
				fmt.Fprintf(&builder, "%s_bucket%s %d\n", f.name,
					renderLabels(s.labels, "le", "+Inf"), s.count)
				fmt.Fprintf(&builder, "%s_sum%s %s\n", f.name, renderLabels(s.labels), formatFloat(s.sum))
				fmt.Fprintf(&builder, "%s_count%s %d\n", f.name, renderLabels(s.labels), s.count)
			}
		}
	}
	_, err := io.WriteString(w, builder.String())
	return err
}

// Gather returns the exposition text, which keeps the handler trivial and makes
// the output assertable in tests.
func (r *Registry) Gather() (string, error) {
	var builder strings.Builder
	if err := r.WriteText(&builder); err != nil {
		return "", err
	}
	return builder.String(), nil
}

// Handler serves the registry for a scrape.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := r.Gather()
		if err != nil {
			http.Error(w, fmt.Sprintf("failed to render metrics: %v", err), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", ContentType)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodHead {
			return
		}
		if _, err := io.WriteString(w, body); err != nil {
			return
		}
	})
}

// ServeHTTP lets a Registry be mounted directly on a mux at any path.
func (r *Registry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.Handler().ServeHTTP(w, req)
}

// MetricNames returns the registered family names, which lets callers and
// tests confirm what a scrape will expose.
func (r *Registry) MetricNames() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.names...)
}

// ErrNotFound is returned by helpers that look up a metric by name.
var ErrNotFound = errors.New("metric not found")

// Value returns the current counter or gauge value for a label set. It is
// intended for tests and diagnostics rather than for the scrape path.
func (r *Registry) Value(name string, labelValues ...string) (float64, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	f, ok := r.families[name]
	if !ok {
		return 0, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	key, _, err := f.labelKey(labelValues)
	if err != nil {
		return 0, err
	}
	s, ok := f.values[key]
	if !ok {
		return 0, fmt.Errorf("%w: %s with labels %v", ErrNotFound, name, labelValues)
	}
	if f.metricType == TypeCounter {
		return s.counter, nil
	}
	return s.gauge, nil
}
