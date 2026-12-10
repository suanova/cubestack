package resolve

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const (
	ns      = "research-a"
	pvcName = "data-7c91f2"
	pvcUID  = types.UID("uid-1")
	pvName  = "pvc-uid-1"
	subPath = "/volumes/csi/csi-vol-abc/def-456"
)

type fakeReader struct {
	pvc *corev1.PersistentVolumeClaim
	pv  *corev1.PersistentVolume
	err error
}

func (f *fakeReader) PVC(context.Context, string, string) (*corev1.PersistentVolumeClaim, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.pvc == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "persistentvolumeclaims"}, pvcName)
	}
	return f.pvc.DeepCopy(), nil
}

func (f *fakeReader) PV(context.Context, string) (*corev1.PersistentVolume, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.pv == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "persistentvolumes"}, pvName)
	}
	return f.pv.DeepCopy(), nil
}

func managedPVC() *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: pvcName, UID: pvcUID,
			Labels: map[string]string{"ai.cubestack.io/data-space": "true"},
		},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: pvName},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
}

func cephFSPV() *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pvName},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
			ClaimRef: &corev1.ObjectReference{
				Kind: "PersistentVolumeClaim", Namespace: ns, Name: pvcName, UID: pvcUID,
			},
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver: "rook-ceph.cephfs.csi.ceph.com",
					VolumeAttributes: map[string]string{
						"clusterID":     "rook-ceph",
						"fsName":        "cephfs",
						"subvolumeName": "csi-vol-abc",
						"subvolumePath": subPath,
					},
				},
			},
		},
	}
}

func testConfig() Config {
	return Config{
		MountRoot:      "/cephfs",
		RootPathPrefix: "/volumes/csi",
		FSName:         "cephfs",
		CSIDriver:      "rook-ceph.cephfs.csi.ceph.com",
	}
}

func TestResolveHappyPath(t *testing.T) {
	r := New(&fakeReader{pvc: managedPVC(), pv: cephFSPV()}, testConfig(), nil)

	got, err := r.Resolve(context.Background(), ns, pvcName, pvcUID)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	want := "/cephfs/csi-vol-abc/def-456"
	if got.SpaceRoot != want {
		t.Errorf("SpaceRoot = %q, want %q", got.SpaceRoot, want)
	}
	if got.PVName != pvName || got.PVCUID != pvcUID || got.Namespace != ns || got.PVCName != pvcName {
		t.Errorf("volume = %+v", got)
	}
}

func TestResolveRejections(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*corev1.PersistentVolumeClaim, *corev1.PersistentVolume)
		reader  *fakeReader
		wantErr error
	}{
		{
			name:    "uid mismatch",
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrUIDMismatch,
		},
		{
			name: "not managed",
			mutate: func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
				p.Labels = nil
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrNotManaged,
		},
		{
			name: "deleting",
			mutate: func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
				now := metav1.Now()
				p.DeletionTimestamp = &now
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrDeleting,
		},
		{
			name: "not bound",
			mutate: func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
				p.Status.Phase = corev1.ClaimPending
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrNotBound,
		},
		{
			name:    "pvc absent",
			reader:  &fakeReader{pv: cephFSPV()},
			wantErr: ErrNotFound,
		},
		{
			name:    "pv absent",
			reader:  &fakeReader{pvc: managedPVC()},
			wantErr: ErrUnavailable,
		},
		{
			name: "foreign driver",
			mutate: func(_ *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) {
				v.Spec.CSI.Driver = "example.com/other"
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrUnsupported,
		},
		{
			name: "foreign filesystem",
			mutate: func(_ *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) {
				v.Spec.CSI.VolumeAttributes["fsName"] = "otherfs"
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrUnsupported,
		},
		{
			name: "no subvolume path",
			mutate: func(_ *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) {
				delete(v.Spec.CSI.VolumeAttributes, "subvolumePath")
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrConfig,
		},
		{
			name: "subvolume path outside the approved prefix",
			mutate: func(_ *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) {
				v.Spec.CSI.VolumeAttributes["subvolumePath"] = "/volumes/other/csi-vol-abc/def"
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrUnsupported,
		},
		{
			name: "subvolume path equal to the approved prefix",
			mutate: func(_ *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) {
				v.Spec.CSI.VolumeAttributes["subvolumePath"] = "/volumes/csi"
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrUnsupported,
		},
		{
			name: "subvolume path under a sibling of the approved prefix",
			mutate: func(_ *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) {
				v.Spec.CSI.VolumeAttributes["subvolumePath"] = "/volumes/csi-other/csi-vol-abc/def"
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrUnsupported,
		},
		{
			name: "pvc without a bound volume name",
			mutate: func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
				p.Spec.VolumeName = ""
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrConfig,
		},
		{
			name: "claimRef points elsewhere",
			mutate: func(_ *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) {
				v.Spec.ClaimRef.UID = types.UID("someone-else")
			},
			reader:  &fakeReader{pvc: managedPVC(), pv: cephFSPV()},
			wantErr: ErrConfig,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Only rebuild the reader's objects when the case mutates them; the
			// absent-pvc/absent-pv cases rely on leaving their presets untouched.
			if tc.mutate != nil {
				pvc, pv := managedPVC(), cephFSPV()
				tc.mutate(pvc, pv)
				tc.reader.pvc, tc.reader.pv = pvc, pv
			}
			uid := pvcUID
			if tc.name == "uid mismatch" {
				uid = types.UID("other-uid")
			}
			r := New(tc.reader, testConfig(), nil)
			if _, err := r.Resolve(context.Background(), ns, pvcName, uid); !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestResolveSurfacesLookupFailureAsUnavailable(t *testing.T) {
	r := New(&fakeReader{err: errors.New("apiserver down")}, testConfig(), nil)
	if _, err := r.Resolve(context.Background(), ns, pvcName, pvcUID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}
