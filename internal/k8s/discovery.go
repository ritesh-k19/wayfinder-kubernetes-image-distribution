package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// DefaultDiscoveryLabelSelector identifies only the Wayfinder agent Pods
// created by the DaemonSet. The Service uses the same component identity.
const DefaultDiscoveryLabelSelector = "app=wayfinder,app.kubernetes.io/component=agent"

// DiscoveredPeer holds contact coordinates for a Wayfinder agent running on
// another Kubernetes node.
type DiscoveredPeer struct {
	NodeName string `json:"node_name"`
	PodName  string `json:"pod_name"`
	PodUID   string `json:"pod_uid,omitempty"`
	PodIP    string `json:"pod_ip"`
	Port     int    `json:"port"`
	Ready    bool   `json:"ready"`
}

// EndpointURL returns the HTTP base URL for probing this peer. net.JoinHostPort
// handles both IPv4 and IPv6 pod addresses correctly.
func (dp DiscoveredPeer) EndpointURL() string {
	if dp.PodIP == "" {
		return ""
	}
	port := dp.Port
	if port <= 0 {
		port = 8080
	}
	return "http://" + net.JoinHostPort(dp.PodIP, strconv.Itoa(port))
}

// DiscoveryService queries the Kubernetes API to discover peer agent pods.
// Polling the API keeps the prototype small while still using Kubernetes as
// the authoritative peer directory.
type DiscoveryService struct {
	clientset     kubernetes.Interface
	namespace     string
	selfPodName   string
	selfNodeName  string
	port          int
	labelSelector string
}

// NewDiscoveryService constructs a discovery service.
func NewDiscoveryService(clientset kubernetes.Interface, namespace, selfPodName, selfNodeName string, port int) *DiscoveryService {
	if namespace == "" {
		namespace = "wayfinder"
	}
	if port <= 0 {
		port = 8080
	}
	return &DiscoveryService{
		clientset:     clientset,
		namespace:     namespace,
		selfPodName:   selfPodName,
		selfNodeName:  selfNodeName,
		port:          port,
		labelSelector: DefaultDiscoveryLabelSelector,
	}
}

// WithLabelSelector overrides the pod label selector used for discovery.
func (d *DiscoveryService) WithLabelSelector(selector string) *DiscoveryService {
	if selector != "" {
		d.labelSelector = selector
	}
	return d
}

// DiscoverPeers lists running Wayfinder agent pods on other nodes. A DaemonSet
// normally has one pod per node, so filtering by the local node is both safe
// and prevents an agent from treating itself as a remote peer.
func (d *DiscoveryService) DiscoverPeers(ctx context.Context) ([]DiscoveredPeer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d.clientset == nil {
		return nil, fmt.Errorf("kubernetes clientset is nil")
	}

	opts := metav1.ListOptions{LabelSelector: d.labelSelector}
	podList, err := d.clientset.CoreV1().Pods(d.namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to list wayfinder pods in namespace %q: %w", d.namespace, err)
	}

	peersByNode := make(map[string]DiscoveredPeer, len(podList.Items))
	for i := range podList.Items {
		pod := &podList.Items[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		// The exact selector above is the primary filter. Keep the explicit
		// component/part-of checks as defense in depth for fake clients or
		// older API responses that do not apply label selectors.
		if component, ok := pod.Labels["app.kubernetes.io/component"]; ok && component != "agent" {
			continue
		}
		if partOf, ok := pod.Labels["app.kubernetes.io/part-of"]; ok && partOf != "wayfinder" {
			continue
		}
		if d.selfPodName != "" && pod.Name == d.selfPodName {
			continue
		}
		if d.selfNodeName != "" && pod.Spec.NodeName == d.selfNodeName {
			continue
		}
		if pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" {
			continue
		}

		peer := DiscoveredPeer{
			NodeName: pod.Spec.NodeName,
			PodName:  pod.Name,
			PodUID:   string(pod.UID),
			PodIP:    pod.Status.PodIP,
			Port:     d.port,
			Ready:    podReady(pod),
		}
		if peer.NodeName == "" {
			// A pod without a node assignment cannot be a stable node peer.
			continue
		}
		if existing, ok := peersByNode[peer.NodeName]; ok {
			// A rolling DaemonSet update can briefly expose two Pods for a
			// node. Prefer a Ready Pod, then retain the first deterministic
			// candidate.
			if (peer.Ready && !existing.Ready) ||
				(peer.Ready == existing.Ready && peer.PodName < existing.PodName) {
				peersByNode[peer.NodeName] = peer
			}
			continue
		}
		peersByNode[peer.NodeName] = peer
	}

	peers := make([]DiscoveredPeer, 0, len(peersByNode))
	for _, peer := range peersByNode {
		peers = append(peers, peer)
	}
	sort.Slice(peers, func(i, j int) bool {
		if peers[i].NodeName == peers[j].NodeName {
			return peers[i].PodName < peers[j].PodName
		}
		return peers[i].NodeName < peers[j].NodeName
	})
	slog.Debug("peer discovery scan completed",
		"namespace", d.namespace,
		"label_selector", d.labelSelector,
		"peers_found", len(peers),
	)
	return peers, nil
}

func podReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
