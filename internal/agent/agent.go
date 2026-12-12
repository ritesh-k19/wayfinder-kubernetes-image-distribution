package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"wayfinder/internal/config"
	"wayfinder/internal/k8s"
	"wayfinder/internal/oci/images"
	"wayfinder/internal/oci/importer"
	"wayfinder/internal/scoring"
)

// Agent encapsulates one Wayfinder daemon running on a Kubernetes node.
type Agent struct {
	cfg           config.Config
	nodeName      string
	podIP         string
	podName       string
	namespace     string
	port          int
	scoringEngine *scoring.Engine
	peerTable     *PeerTable
	collector     *k8s.NodeCollector
	discovery     *k8s.DiscoveryService
	syncer        *Syncer
	server        *Server
	// imageCatalog is this node's Wayfinder content index, or nil when no
	// content root is configured.
	imageCatalog *images.Catalog
}

// NewAgent initializes the Kubernetes client, local collector, discovery
// service, peer table, scorer, and HTTP API. A missing client is tolerated for
// local development, but can be made fatal with WAYFINDER_REQUIRE_KUBERNETES.
func NewAgent(cfg config.Config, kubeconfigPath string) (*Agent, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid agent configuration: %w", err)
	}
	requireKubernetes := envBool("WAYFINDER_REQUIRE_KUBERNETES")
	if requireKubernetes {
		for _, name := range []string{"NODE_NAME", "POD_NAME", "POD_NAMESPACE", "POD_IP"} {
			if strings.TrimSpace(os.Getenv(name)) == "" {
				return nil, fmt.Errorf("%s is required when WAYFINDER_REQUIRE_KUBERNETES=true", name)
			}
		}
	}

	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		hostname, err := os.Hostname()
		if err == nil && hostname != "" {
			nodeName = hostname
		} else {
			nodeName = "unknown-node"
		}
	}

	podIP := os.Getenv("POD_IP")
	if podIP == "" {
		podIP = "127.0.0.1"
	}
	podName := os.Getenv("POD_NAME")
	if podName == "" {
		podName = "wayfinder-agent-local"
	}
	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		namespace = "wayfinder"
	}
	port := envInt("WAYFINDER_PORT", 8080)
	pollInterval := envDuration("WAYFINDER_POLL_INTERVAL", 5*time.Second)
	clientset, err := k8s.NewClientset(kubeconfigPath)
	if err != nil {
		if requireKubernetes {
			return nil, fmt.Errorf("initialize Kubernetes client: %w", err)
		}
		slog.Warn("could not initialize Kubernetes clientset; proceeding in standalone/mock mode", "error", err)
		clientset = nil
	}
	if requireKubernetes {
		validationCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = k8s.ValidateClusterAccess(validationCtx, clientset, nodeName, namespace)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("validate Kubernetes access: %w", err)
		}
	}

	scoringEngine := scoring.NewEngine(cfg.Scoring)
	peerTable := NewPeerTable()
	telemetryMaxAge := 3 * pollInterval
	if telemetryMaxAge < defaultPeerTelemetryMaxAge {
		telemetryMaxAge = defaultPeerTelemetryMaxAge
	}
	peerTable.SetMaxTelemetryAge(telemetryMaxAge)
	collector := k8s.NewNodeCollector(clientset, nodeName, podIP)

	var discovery *k8s.DiscoveryService
	if clientset != nil {
		discovery = k8s.NewDiscoveryService(clientset, namespace, podName, nodeName, port)
	}
	syncer := NewSyncer(discovery, peerTable, pollInterval)
	server := NewServer(collector, peerTable, scoringEngine, nodeName, port)
	// The syncer and the HTTP server share one registry so /metrics reflects
	// both live peer telemetry and selection decisions.
	syncer.SetMetrics(server.Metrics())

	// A content root turns on Wayfinder image advertisement: the agent can then
	// report the images it holds as verified local content and import new ones.
	// Without it the agent still runs, and /images reports complete=false
	// instead of passing kubelet inventory off as verified content.
	var contentCatalog *images.Catalog
	if root := strings.TrimSpace(os.Getenv("WAYFINDER_CONTENT_ROOT")); root != "" {
		source := importer.Source{
			Scheme: envString("WAYFINDER_IMAGE_SOURCE_SCHEME", "http"),
			Host:   strings.TrimSpace(os.Getenv("WAYFINDER_IMAGE_SOURCE")),
		}
		catalog, imageImporter, err := buildContentStore(root, source)
		if err != nil {
			return nil, fmt.Errorf("initialize Wayfinder content store: %w", err)
		}
		server.SetImageService(catalog, imageImporter, source)
		contentCatalog = catalog

		existing, listErr := catalog.ListComplete()
		if listErr != nil {
			slog.Warn("could not list existing Wayfinder content", "root", root, "error", listErr)
		} else {
			slog.Info("Wayfinder content store ready",
				"root", root,
				"image_count", len(existing),
				"image_source", source.String(),
			)
		}
	} else {
		slog.Info("no WAYFINDER_CONTENT_ROOT set; image advertisement is disabled")
	}

	// Resolve the local node's labels once at startup so selection uses the
	// same topology values as peer telemetry. The readiness endpoint stays
	// unavailable if the initial Kubernetes read fails.
	serverReady := clientset != nil
	if clientset != nil {
		initialCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if snapshot, collectErr := collector.Collect(initialCtx, 0); collectErr == nil && !strings.Contains(snapshot.TelemetryNotes, "failed to get node") {
			server.SetLocalLocality(snapshot.Locality)
		}
		cancel()
	}
	server.SetReady(serverReady)

	return &Agent{
		cfg:           cfg,
		nodeName:      nodeName,
		podIP:         podIP,
		podName:       podName,
		namespace:     namespace,
		port:          port,
		scoringEngine: scoringEngine,
		peerTable:     peerTable,
		collector:     collector,
		discovery:     discovery,
		syncer:        syncer,
		server:        server,
		imageCatalog:  contentCatalog,
	}, nil
}

// Run starts the HTTP API and background discovery/telemetry loops, then
// blocks until the context is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	slog.Info("initializing Wayfinder DaemonSet agent",
		"node_name", a.nodeName,
		"pod_name", a.podName,
		"pod_ip", a.podIP,
		"namespace", a.namespace,
		"port", a.port,
	)

	if err := a.server.Start(); err != nil {
		return fmt.Errorf("start HTTP server: %w", err)
	}
	a.syncer.Start(ctx)

	slog.Info("Wayfinder agent is running", "ready", a.server.Ready())
	<-ctx.Done()
	slog.Info("stopping Wayfinder agent")
	a.syncer.Stop()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return a.server.Shutdown(shutdownCtx)
}

func envInt(name string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 || parsed > 65535 {
		slog.Warn("invalid environment integer; using fallback", "name", name, "value", value, "fallback", fallback)
		return fallback
	}
	return parsed
}

func envDuration(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		slog.Warn("invalid environment duration; using fallback", "name", name, "value", value, "fallback", fallback)
		return fallback
	}
	return parsed
}

func envBool(name string) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return false
	}
	parsed, err := strconv.ParseBool(value)
	return err == nil && parsed
}

// envString returns a trimmed environment value or the fallback when it is
// unset or empty.
func envString(name, fallback string) string {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	return value
}
