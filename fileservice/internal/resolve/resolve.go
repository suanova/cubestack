// Package resolve turns (namespace, PVC name) into the host directory holding
// that data space, and answers whether the claim may be served at all.
//
// The path comes from the PV's verified CSI fields: ceph-csi records the
// subvolume path it provisioned in volumeAttributes.subvolumePath, and that path
// is the space's data root (see issue #597 for the on-cluster evidence). Nothing
// here guesses a path from the claim's name.
//
// Errors wrap only the sentinel; the cause stays as text, not in the chain, so the HTTP layer maps a status from the sentinel alone.
package resolve

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/suanova/cubestack/fileservice/internal/config"
	"github.com/suanova/cubestack/fileservice/internal/kube"
)

var (
	ErrNotFound    = errors.New("data space not found")
	ErrUIDMismatch = errors.New("pvc uid mismatch")
	ErrNotManaged  = errors.New("pvc is not a data space")
	ErrNotBound    = errors.New("pvc is not bound")
	ErrDeleting    = errors.New("data space is deleting")
	ErrUnsupported = errors.New("unsupported storage backend")
	ErrConfig      = errors.New("storage configuration error")
	ErrUnavailable = errors.New("storage lookup failed")
	ErrTypeInvalid = errors.New("data space type is missing or unknown")
)

// The fixed file identities of the two space types (design §5.4). A container
// space belongs to the uid its environments run as; a VM space to the host-side
// virtiofsd identity, which the guest reaches through root/sudo.
const (
	containerOwnerUID, containerOwnerGID = 1000, 1000
	vmOwnerUID, vmOwnerGID               = 107, 107
)

type Volume struct {
	Namespace string
	PVCName   string
	PVCUID    types.UID
	PVName    string
	SpaceRoot string
	// Type is the claim's data-space-type annotation, empty when it states none.
	// It decides the owner of everything the service writes; the design makes it
	// immutable after creation, so caching it with the rest of the volume is safe.
	Type string
}

// Owner is the uid/gid new content in this space belongs to.
//
// A space whose type is missing or not one of the two is an error, not a guess:
// the design forbids inferring it from the claim's name, from the files already
// in the space, or from whoever is asking (§5.4).
func (v *Volume) Owner() (int, int, error) {
	switch v.Type {
	case config.DataSpaceTypeContainer:
		return containerOwnerUID, containerOwnerGID, nil
	case config.DataSpaceTypeVM:
		return vmOwnerUID, vmOwnerGID, nil
	}
	return 0, 0, fmt.Errorf("%w: %q", ErrTypeInvalid, v.Type)
}

type Config struct {
	MountRoot      string
	RootPathPrefix string
	FSName         string
	CSIDriver      string
}

func ConfigFrom(c config.Config) Config {
	return Config{
		MountRoot:      c.MountRoot,
		RootPathPrefix: c.RootPathPrefix,
		FSName:         c.FSName,
		CSIDriver:      c.CSIDriver,
	}
}

type Resolver struct {
	kube  kube.Reader
	cfg   Config
	cache *Cache
	now   func() time.Time
}

func New(k kube.Reader, cfg Config, cache *Cache) *Resolver {
	return &Resolver{kube: k, cfg: cfg, cache: cache, now: time.Now}
}

func (r *Resolver) Resolve(ctx context.Context, namespace, name string, uid types.UID) (*Volume, error) {
	pvc, err := r.kube.PVC(ctx, namespace, name)
	switch {
	case apierrors.IsNotFound(err):
		r.drop(uid)
		return nil, ErrNotFound
	case err != nil:
		//nolint:errorlint // the cause is deliberately kept out of the chain (see the package doc)
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}

	if uid != "" && pvc.UID != uid {
		return nil, ErrUIDMismatch
	}
	if pvc.Labels[config.DataSpaceLabel] != "true" {
		return nil, ErrNotManaged
	}
	if pvc.DeletionTimestamp != nil {
		r.drop(pvc.UID)
		return nil, ErrDeleting
	}
	if pvc.Status.Phase != corev1.ClaimBound {
		return nil, ErrNotBound
	}

	pvName := pvc.Spec.VolumeName
	if pvName == "" {
		return nil, fmt.Errorf("%w: pvc %s/%s has no bound volume", ErrConfig, namespace, name)
	}
	if v, ok := r.lookup(pvc.UID, pvName); ok {
		// The type is the claim's annotation, and the claim was just read: take
		// it from this read rather than from the one the entry was built with,
		// or an edited annotation would not be seen until the entry expires.
		hit := *v
		hit.Type = pvc.Annotations[config.DataSpaceTypeAnnotation]
		return &hit, nil
	}

	pv, err := r.kube.PV(ctx, pvName)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: volume %s not found", ErrUnavailable, pvName)
	}
	if err != nil {
		//nolint:errorlint // the cause is deliberately kept out of the chain (see the package doc)
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}

	vol, err := r.fromPV(pvc.UID, namespace, name, pv)
	if err != nil {
		return nil, err
	}
	vol.Type = pvc.Annotations[config.DataSpaceTypeAnnotation]
	r.store(vol)
	return vol, nil
}

func (r *Resolver) fromPV(uid types.UID, namespace, name string, pv *corev1.PersistentVolume) (*Volume, error) {
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != r.cfg.CSIDriver {
		return nil, fmt.Errorf("%w: driver %q", ErrUnsupported, driverOf(pv))
	}
	ref := pv.Spec.ClaimRef
	if ref == nil || ref.Namespace != namespace || ref.Name != name || ref.UID != uid {
		return nil, fmt.Errorf("%w: volume %s is not bound to %s/%s", ErrConfig, pv.Name, namespace, name)
	}
	attrs := pv.Spec.CSI.VolumeAttributes
	if attrs["fsName"] != r.cfg.FSName {
		return nil, fmt.Errorf("%w: filesystem %q", ErrUnsupported, attrs["fsName"])
	}

	subPath := attrs["subvolumePath"]
	if subPath == "" {
		return nil, fmt.Errorf("%w: volume %s has no subvolumePath", ErrConfig, pv.Name)
	}
	root, err := r.spaceRoot(subPath)
	if err != nil {
		return nil, err
	}
	return &Volume{Namespace: namespace, PVCName: name, PVCUID: uid, PVName: pv.Name, SpaceRoot: root}, nil
}

// spaceRoot maps the backend path recorded on the PV onto the approved parent
// directory this pod has mounted. A path outside that parent is not ours to
// serve, even when the PV is otherwise valid.
func (r *Resolver) spaceRoot(subPath string) (string, error) {
	clean := filepath.Clean(subPath)
	// Clean the configured prefix here too: ConfigFrom skips the normalisation
	// config.load performs, so the caller may pass a trailing slash.
	prefix := filepath.Clean(r.cfg.RootPathPrefix)
	if !strings.HasPrefix(clean, prefix+"/") {
		return "", fmt.Errorf("%w: subvolume path %q is outside %q", ErrUnsupported, subPath, prefix)
	}
	rel := strings.TrimPrefix(clean, prefix)
	return filepath.Join(r.cfg.MountRoot, rel), nil
}

func driverOf(pv *corev1.PersistentVolume) string {
	if pv.Spec.CSI == nil {
		return ""
	}
	return pv.Spec.CSI.Driver
}

func (r *Resolver) lookup(uid types.UID, pvName string) (*Volume, bool) {
	if r.cache == nil {
		return nil, false
	}
	return r.cache.Get(uid, pvName, r.now())
}

func (r *Resolver) store(v *Volume) {
	if r.cache != nil {
		r.cache.Put(v, r.now())
	}
}

func (r *Resolver) drop(uid types.UID) {
	if r.cache != nil && uid != "" {
		r.cache.Drop(uid)
	}
}
