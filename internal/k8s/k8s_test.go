package k8s

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"wayfinder/internal/models"
)

func TestNodeCollectorUsesKubernetesNodeStatus(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "worker-a",
			Labels: map[string]string{
				"topology.kubernetes.io/region": "region-a",
				"topology.kubernetes.io/zone":   "zone-a",
				"wayfinder.io/rack":             "rack-a",
			},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionTrue},
			},
			Images: []corev1.ContainerImage{{
				Names:     []string{"registry.example.test:5000/team/app:v1"},
				SizeBytes: 1234,
			}},
		},
	}

	client := fake.NewSimpleClientset(node)
	collector := NewNodeCollectorWithProcRoot(client, "worker-a", "10.0.0.10", t.TempDir())
	snapshot, err := collector.Collect(context.Background(), 2)
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}

	if snapshot.Health != models.HealthDegraded {
		t.Fatalf("health = %s, want DEGRADED", snapshot.Health)
	}
	if !snapshot.ReadyCondition || !snapshot.MemoryPressure {
		t.Fatalf("expected ready node with memory pressure, got %+v", snapshot)
	}
	if snapshot.Locality != (models.Locality{Region: "region-a", Zone: "zone-a", Rack: "rack-a"}) {
		t.Fatalf("unexpected locality: %+v", snapshot.Locality)
	}
	image, ok := snapshot.AvailableImages["registry.example.test:5000/team/app:v1"]
	if !ok || image.SizeBytes != 1234 {
		t.Fatalf("expected reported image in inventory, got %+v", snapshot.AvailableImages)
	}
	if _, ok := snapshot.AvailableImages["app:v1"]; !ok {
		t.Fatalf("expected short image alias in inventory, got %+v", snapshot.AvailableImages)
	}
	if snapshot.CPUPercent < 0 || snapshot.CPUPercent > 100 || snapshot.MemoryPercent < 0 || snapshot.MemoryPercent > 100 {
		t.Fatalf("resource percentages out of range: cpu=%v mem=%v", snapshot.CPUPercent, snapshot.MemoryPercent)
	}
}

func TestValidateClusterAccess(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "agent-a", Namespace: "wayfinder", Labels: map[string]string{"app": "wayfinder"},
	}}
	client := fake.NewSimpleClientset(node, pod)
	if err := ValidateClusterAccess(context.Background(), client, "worker-a", "wayfinder"); err != nil {
		t.Fatalf("ValidateClusterAccess() error = %v", err)
	}
}

func TestDiscoveryReturnsOnlyRunningPeersOnOtherNodes(t *testing.T) {
	pods := []corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wayfinder-self",
				Namespace: "wayfinder",
				Labels: map[string]string{
					"app":                         "wayfinder",
					"app.kubernetes.io/component": "agent",
				},
			},
			Spec:   corev1.PodSpec{NodeName: "node-a"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wayfinder-remote",
				Namespace: "wayfinder",
				Labels: map[string]string{
					"app":                         "wayfinder",
					"app.kubernetes.io/component": "agent",
				},
			},
			Spec:   corev1.PodSpec{NodeName: "node-b"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wayfinder-pending",
				Namespace: "wayfinder",
				Labels: map[string]string{
					"app":                         "wayfinder",
					"app.kubernetes.io/component": "agent",
				},
			},
			Spec:   corev1.PodSpec{NodeName: "node-c"},
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wayfinder-unrelated-component",
				Namespace: "wayfinder",
				Labels: map[string]string{
					"app":                         "wayfinder",
					"app.kubernetes.io/component": "other",
				},
			},
			Spec:   corev1.PodSpec{NodeName: "node-e"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.5"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "other-app",
				Namespace: "wayfinder",
				Labels:    map[string]string{"app": "other"},
			},
			Spec:   corev1.PodSpec{NodeName: "node-d"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.4"},
		},
	}
	objects := make([]runtime.Object, 0, len(pods))
	for i := range pods {
		objects = append(objects, &pods[i])
	}
	client := fake.NewSimpleClientset(objects...)
	discovery := NewDiscoveryService(client, "wayfinder", "wayfinder-self", "node-a", 8080)

	peers, err := discovery.DiscoverPeers(context.Background())
	if err != nil {
		t.Fatalf("DiscoverPeers() error = %v", err)
	}
	if len(peers) != 1 {
		t.Fatalf("got %d peers, want 1: %+v", len(peers), peers)
	}
	if peers[0].NodeName != "node-b" || peers[0].PodIP != "10.0.0.2" {
		t.Fatalf("unexpected peer: %+v", peers[0])
	}
}
