package kube

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestPVCReadsByName(t *testing.T) {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "research-a", Name: "data-7c91f2", UID: types.UID("uid-1")},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pvc-uid-1"},
	}
	c := NewClient(k8sfake.NewSimpleClientset(pvc))

	got, err := c.PVC(context.Background(), "research-a", "data-7c91f2")
	if err != nil {
		t.Fatalf("PVC: %v", err)
	}
	if got.UID != types.UID("uid-1") || got.Spec.VolumeName != "pvc-uid-1" {
		t.Errorf("got %+v", got)
	}
}

func TestPVCMissingIsNotFound(t *testing.T) {
	c := NewClient(k8sfake.NewSimpleClientset())
	_, err := c.PVC(context.Background(), "research-a", "absent")
	if !apierrors.IsNotFound(err) {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

func TestPVReadsByName(t *testing.T) {
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-uid-1"},
		Spec:       corev1.PersistentVolumeSpec{StorageClassName: "cephfs-ephemeral"},
	}
	c := NewClient(k8sfake.NewSimpleClientset(pv))

	got, err := c.PV(context.Background(), "pvc-uid-1")
	if err != nil {
		t.Fatalf("PV: %v", err)
	}
	if got.Spec.StorageClassName != "cephfs-ephemeral" {
		t.Errorf("got %+v", got.Spec)
	}
}
