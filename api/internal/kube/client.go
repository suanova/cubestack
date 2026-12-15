// Package kube reads the two Kubernetes objects the file service needs: the PVC
// that names a data space and the PV that carries its backend path.
//
// The surface is deliberately get-only: no list, no watch, no informer. The
// per-request PVC read is what keeps a deleted or recreated claim from being
// served out of a stale cache (design §7.2).
package kube

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type Reader interface {
	PVC(ctx context.Context, namespace, name string) (*corev1.PersistentVolumeClaim, error)
	PV(ctx context.Context, name string) (*corev1.PersistentVolume, error)
}

type Client struct{ cs kubernetes.Interface }

func NewClient(cs kubernetes.Interface) *Client { return &Client{cs: cs} }

func NewInCluster() (*Client, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("in-cluster config: %w", err)
	}
	// client-go's default (5 QPS, burst 10) throttles below MaxConcurrent and
	// makes slot-holding requests queue in the client-side limiter.
	cfg.QPS = 50
	cfg.Burst = 100
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("kubernetes client: %w", err)
	}
	return NewClient(cs), nil
}

func (c *Client) PVC(ctx context.Context, namespace, name string) (*corev1.PersistentVolumeClaim, error) {
	return c.cs.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (c *Client) PV(ctx context.Context, name string) (*corev1.PersistentVolume, error) {
	return c.cs.CoreV1().PersistentVolumes().Get(ctx, name, metav1.GetOptions{})
}
