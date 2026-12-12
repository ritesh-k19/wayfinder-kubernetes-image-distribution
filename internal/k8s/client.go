package k8s

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// NewClientset initializes a Kubernetes clientset.
// It prioritizes in-cluster configuration (when running in a Pod) and falls back
// to local kubeconfig for out-of-cluster execution and local testing.
// ValidateClusterAccess verifies the minimum API and RBAC permissions needed
// by the DaemonSet agent: read its own Node and list Wayfinder Pods.
func ValidateClusterAccess(ctx context.Context, clientset kubernetes.Interface, nodeName, namespace string) error {
	if clientset == nil {
		return fmt.Errorf("kubernetes clientset is nil")
	}
	if nodeName == "" {
		return fmt.Errorf("node name is required for Kubernetes access validation")
	}
	if namespace == "" {
		namespace = "wayfinder"
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{}); err != nil {
		return fmt.Errorf("get node %q: %w", nodeName, err)
	}
	if _, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: DefaultDiscoveryLabelSelector}); err != nil {
		return fmt.Errorf("list wayfinder pods in namespace %q: %w", namespace, err)
	}
	return nil
}

func NewClientset(kubeconfigPath string) (kubernetes.Interface, error) {
	// 1. Try in-cluster configuration
	config, err := rest.InClusterConfig()
	if err == nil {
		config.Timeout = 5 * time.Second
		return kubernetes.NewForConfig(config)
	}

	// 2. Fall back to specified or default kubeconfig
	if kubeconfigPath == "" {
		kubeconfigPath = os.Getenv("KUBECONFIG")
		if kubeconfigPath == "" {
			home, homeErr := os.UserHomeDir()
			if homeErr != nil {
				return nil, fmt.Errorf("failed to detect user home directory for kubeconfig: %w", homeErr)
			}
			kubeconfigPath = filepath.Join(home, ".kube", "config")
		}
	}

	config, err = clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to build kubeconfig from %q: %w", kubeconfigPath, err)
	}
	config.Timeout = 5 * time.Second

	return kubernetes.NewForConfig(config)
}
