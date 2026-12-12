package k8s

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"wayfinder/internal/models"
)

// NodeTelemetrySnapshot is the public telemetry document served by an agent.
// The node fields come from the Kubernetes API; CPU and memory are sampled
// from the host's /proc when the DaemonSet mount is available.
type NodeTelemetrySnapshot struct {
	NodeName        string                           `json:"node_name"`
	PodIP           string                           `json:"pod_ip"`
	Locality        models.Locality                  `json:"locality"`
	Health          models.HealthStatus              `json:"health"`
	ReadyCondition  bool                             `json:"ready_condition"`
	MemoryPressure  bool                             `json:"memory_pressure"`
	DiskPressure    bool                             `json:"disk_pressure"`
	PIDPressure     bool                             `json:"pid_pressure"`
	CPUPercent      float64                          `json:"cpu_percent"`
	MemoryPercent   float64                          `json:"memory_percent"`
	ActiveTransfers int                              `json:"active_transfers"`
	AvailableImages map[string]models.ContainerImage `json:"available_images"`
	CollectedAt     time.Time                        `json:"collected_at"`
	TelemetryNotes  string                           `json:"telemetry_notes,omitempty"`
}

// NodeCollector collects node health, conditions, best-effort image inventory,
// and host resource utilization. It is safe to call from multiple HTTP handlers.
type NodeCollector struct {
	clientset kubernetes.Interface
	nodeName  string
	podIP     string
	procRoot  string

	resourceMu  sync.Mutex
	previousCPU *cpuSample
	lastCPUNote string
}

type cpuSample struct {
	total float64
	idle  float64
}

// NewNodeCollector creates a collector for the given node. In a DaemonSet,
// HOST_PROC_ROOT is set to /host/proc so utilization reflects the node rather
// than only the agent container. Outside Kubernetes, /proc is used when
// available and runtime statistics provide a safe development fallback.
func NewNodeCollector(clientset kubernetes.Interface, nodeName, podIP string) *NodeCollector {
	procRoot := os.Getenv("HOST_PROC_ROOT")
	if procRoot == "" {
		procRoot = "/proc"
	}
	return NewNodeCollectorWithProcRoot(clientset, nodeName, podIP, procRoot)
}

// NewNodeCollectorWithProcRoot is equivalent to NewNodeCollector but allows a
// caller or test to provide an explicit proc filesystem root.
func NewNodeCollectorWithProcRoot(clientset kubernetes.Interface, nodeName, podIP, procRoot string) *NodeCollector {
	if procRoot == "" {
		procRoot = "/proc"
	}
	return &NodeCollector{
		clientset: clientset,
		nodeName:  nodeName,
		podIP:     podIP,
		procRoot:  procRoot,
	}
}

// ProcRoot returns the filesystem root used for host resource samples.
func (c *NodeCollector) ProcRoot() string {
	return c.procRoot
}

// Collect gathers local node status from the Kubernetes API and host resource
// utilization. An API lookup error is recorded in TelemetryNotes rather than
// making the HTTP telemetry endpoint unavailable; the health value remains
// UNHEALTHY until the node can be read successfully.
func (c *NodeCollector) Collect(ctx context.Context, activeTransfers int) (NodeTelemetrySnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if activeTransfers < 0 {
		activeTransfers = 0
	}

	snapshot := NodeTelemetrySnapshot{
		NodeName:        c.nodeName,
		PodIP:           c.podIP,
		Locality:        defaultLocality(c.nodeName),
		Health:          models.HealthUnhealthy,
		ActiveTransfers: activeTransfers,
		AvailableImages: make(map[string]models.ContainerImage),
		CollectedAt:     time.Now().UTC(),
	}

	// Query the Kubernetes Node API for readiness, pressure, labels, and the
	// best-effort image list reported by the kubelet.
	if c.clientset != nil && c.nodeName != "" {
		node, err := c.clientset.CoreV1().Nodes().Get(ctx, c.nodeName, metav1.GetOptions{})
		if err != nil {
			snapshot.TelemetryNotes = fmt.Sprintf("failed to get node %q from K8s API: %v", c.nodeName, err)
		} else {
			c.populateNodeStatus(&snapshot, node)
		}
	} else {
		// Standalone/mock mode used by local tests and the simulator.
		snapshot.Health = models.HealthHealthy
		snapshot.ReadyCondition = true
		snapshot.TelemetryNotes = "running in local/mock mode without K8s API clientset"
	}

	cpuPct, memPct, resourceNote := c.collectHostResources()
	snapshot.CPUPercent = cpuPct
	snapshot.MemoryPercent = memPct
	if resourceNote != "" {
		if snapshot.TelemetryNotes != "" {
			snapshot.TelemetryNotes += "; " + resourceNote
		} else {
			snapshot.TelemetryNotes = resourceNote
		}
	}

	return snapshot, nil
}

func defaultLocality(nodeName string) models.Locality {
	return models.Locality{
		Region: "default-region",
		Zone:   "default-zone",
		Rack:   nodeName,
	}
}

// populateNodeStatus inspects Kubernetes Node conditions, locality labels, and
// the best-effort image inventory in Node.Status.Images.
func (c *NodeCollector) populateNodeStatus(snapshot *NodeTelemetrySnapshot, node *corev1.Node) {
	if node == nil {
		return
	}

	labels := node.Labels
	zone := firstNonEmpty(
		labels["topology.kubernetes.io/zone"],
		labels["failure-domain.beta.kubernetes.io/zone"],
		"default-zone",
	)
	region := firstNonEmpty(
		labels["topology.kubernetes.io/region"],
		labels["failure-domain.beta.kubernetes.io/region"],
		"default-region",
	)
	rack := firstNonEmpty(
		labels["topology.kubernetes.io/rack"],
		labels["wayfinder.io/rack"],
		node.Name,
	)
	snapshot.Locality = models.Locality{Region: region, Zone: zone, Rack: rack}

	for _, cond := range node.Status.Conditions {
		switch cond.Type {
		case corev1.NodeReady:
			snapshot.ReadyCondition = cond.Status == corev1.ConditionTrue
		case corev1.NodeMemoryPressure:
			snapshot.MemoryPressure = cond.Status == corev1.ConditionTrue
		case corev1.NodeDiskPressure:
			snapshot.DiskPressure = cond.Status == corev1.ConditionTrue
		case corev1.NodePIDPressure:
			snapshot.PIDPressure = cond.Status == corev1.ConditionTrue
		}
	}

	if !snapshot.ReadyCondition {
		snapshot.Health = models.HealthUnhealthy
	} else if snapshot.MemoryPressure || snapshot.DiskPressure || snapshot.PIDPressure {
		snapshot.Health = models.HealthDegraded
	} else {
		snapshot.Health = models.HealthHealthy
	}

	// Node.Status.Images is a best-effort signal reported by the kubelet. It
	// is not an authoritative containerd image cache API; real image
	// interception is intentionally outside this prototype's scope.
	if snapshot.AvailableImages == nil {
		snapshot.AvailableImages = make(map[string]models.ContainerImage)
	}
	for _, reported := range node.Status.Images {
		for _, rawName := range reported.Names {
			name, tag, digest := parseImageReference(rawName)
			if name == "" {
				continue
			}
			image := models.ContainerImage{
				Name:      name,
				Tag:       tag,
				Digest:    digest,
				SizeBytes: reported.SizeBytes,
			}
			snapshot.AvailableImages[rawName] = image
			if digest == "" {
				snapshot.AvailableImages[name] = image
				snapshot.AvailableImages[image.FullName()] = image
			}
			// Also expose the common short repository form (for example,
			// nginx:1.25) so the existing image gate can match requests that
			// omit a registry prefix.
			shortName := name
			if slash := strings.LastIndex(shortName, "/"); slash >= 0 {
				shortName = shortName[slash+1:]
			}
			if shortName != "" {
				if tag != "" {
					snapshot.AvailableImages[shortName+":"+tag] = image
				}
			}
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// parseImageReference handles registry ports and digest references without
// mistaking the registry's port for an image tag.
func parseImageReference(raw string) (name string, tag string, digest string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", ""
	}
	if at := strings.LastIndex(raw, "@"); at > 0 {
		return raw[:at], "", raw[at+1:]
	}
	lastSlash := strings.LastIndex(raw, "/")
	lastColon := strings.LastIndex(raw, ":")
	if lastColon > lastSlash {
		return raw[:lastColon], raw[lastColon+1:], ""
	}
	return raw, "latest", ""
}

// splitImageReference is retained for callers that only need repository/tag
// components.
func splitImageReference(raw string) (name string, tag string) {
	name, tag, _ = parseImageReference(raw)
	return name, tag
}

// collectHostResources samples memory and CPU utilization from the configured
// proc root. The first CPU sample uses load average when available; later
// samples calculate busy CPU time from /proc/stat deltas.
func (c *NodeCollector) collectHostResources() (float64, float64, string) {
	memPct, memNote := getMemoryUtilizationAt(c.procRoot)

	c.resourceMu.Lock()
	defer c.resourceMu.Unlock()
	cpuPct, nextSample, cpuNote := getCPUUtilizationAt(c.procRoot, c.previousCPU)
	c.previousCPU = nextSample
	if cpuNote == "" {
		cpuNote = c.lastCPUNote
	} else {
		c.lastCPUNote = cpuNote
	}

	var notes []string
	if memNote != "" {
		notes = append(notes, memNote)
	}
	if cpuNote != "" {
		notes = append(notes, cpuNote)
	}
	return cpuPct, memPct, strings.Join(notes, "; ")
}

func getMemoryUtilization() (float64, string) {
	return getMemoryUtilizationAt("/proc")
}

func getMemoryUtilizationAt(root string) (float64, string) {
	f, err := os.Open(filepath.Join(root, "meminfo"))
	if err == nil {
		defer f.Close()
		scanner := bufio.NewScanner(f)
		var memTotal, memAvailable float64
		var hasTotal, hasAvailable bool
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) < 2 {
				continue
			}
			value, parseErr := strconv.ParseFloat(fields[1], 64)
			if parseErr != nil {
				continue
			}
			switch strings.TrimSuffix(fields[0], ":") {
			case "MemTotal":
				memTotal = value
				hasTotal = true
			case "MemAvailable":
				memAvailable = value
				hasAvailable = true
			}
		}
		if hasTotal && hasAvailable && memTotal > 0 && memAvailable >= 0 {
			used := memTotal - memAvailable
			return clampPercent((used / memTotal) * 100.0), fmt.Sprintf("memory from %s/meminfo", root)
		}
	}

	// Go runtime statistics are useful for Windows development and tests.
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	if stats.Sys > 0 {
		pct := float64(stats.HeapAlloc) / float64(stats.Sys) * 100.0
		return clampPercent(pct), "memory estimated from runtime.MemStats (non-Linux fallback)"
	}
	return 10.0, "default baseline memory metric"
}

func getCPUUtilization() (float64, string) {
	pct, _, note := getCPUUtilizationAt("/proc", nil)
	return pct, note
}

func getCPUUtilizationAt(root string, previous *cpuSample) (float64, *cpuSample, string) {
	if sample, err := readCPUSample(filepath.Join(root, "stat")); err == nil {
		if previous != nil {
			totalDelta := sample.total - previous.total
			idleDelta := sample.idle - previous.idle
			if totalDelta > 0 && idleDelta >= 0 {
				busy := totalDelta - idleDelta
				return clampPercent((busy / totalDelta) * 100.0), &sample, "CPU from /proc/stat"
			}
		}
		// The load average is a reasonable first observation until two
		// /proc/stat samples have established a delta.
		if load, err := getLoadAverageAt(root); err == nil {
			cores := float64(runtime.NumCPU())
			if cores <= 0 {
				cores = 1
			}
			return clampPercent(load / cores * 100.0), &sample, "CPU from /proc/loadavg (initial sample)"
		}
		return 0, &sample, "CPU initialized from /proc/stat; waiting for a second sample"
	}

	// Fallback to a lightweight runtime estimate outside Linux.
	estimate := float64(runtime.NumGoroutine() * 2)
	return clampPercent(estimate), nil, "CPU estimated from active runtime goroutines (non-Linux fallback)"
}

func readCPUSample(path string) (cpuSample, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return cpuSample{}, err
	}
	line := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return cpuSample{}, fmt.Errorf("invalid aggregate CPU line in %s", path)
	}

	var total, idle float64
	for i, field := range fields[1:] {
		value, parseErr := strconv.ParseFloat(field, 64)
		if parseErr != nil {
			return cpuSample{}, fmt.Errorf("invalid CPU value %q: %w", field, parseErr)
		}
		total += value
		// Linux /proc/stat fields: user, nice, system, idle, iowait, ...
		if i == 3 || i == 4 {
			idle += value
		}
	}
	if total <= 0 {
		return cpuSample{}, fmt.Errorf("CPU counters are not positive in %s", path)
	}
	return cpuSample{total: total, idle: idle}, nil
}

func getLoadAverageAt(root string) (float64, error) {
	data, err := os.ReadFile(filepath.Join(root, "loadavg"))
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, fmt.Errorf("load average is empty")
	}
	return strconv.ParseFloat(fields[0], 64)
}

// clampPercent keeps telemetry values in the range expected by the existing
// scoring engine.
func clampPercent(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
