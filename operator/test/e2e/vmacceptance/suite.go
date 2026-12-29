package vmacceptance

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	envRunID       = "VM_E2E_RUN_ID"
	envNamespace   = "VM_E2E_NAMESPACE"
	envPlatformNS  = "VM_E2E_PLATFORM_NAMESPACE"
	envImage       = "VM_E2E_IMAGE"
	envProxy       = "VM_E2E_PROXY"
	envUpTimeout   = "VM_E2E_UP_TIMEOUT"
	envStopTimeout = "VM_E2E_STOP_TIMEOUT"
	envAllowKind   = "VM_E2E_ALLOW_KIND"
	envUnderlay    = "VM_E2E_UNDERLAY_POOL"
	envRoCEPool    = "VM_E2E_RDMA_POOL"
	envSharedPVC   = "VM_E2E_SHARED_PVC"
	envFailingImg  = "VM_E2E_FAILING_IMAGE"
	envNoAgentImg  = "VM_E2E_NO_AGENT_IMAGE"
	envGPUImg      = "VM_E2E_GPU_IMAGE"
	envEvidence    = "VM_E2E_EVIDENCE"
	envCPU         = "VM_E2E_CPU"
	envMemory      = "VM_E2E_MEMORY"
	envUpSamples   = "VM_E2E_TIMING_SAMPLES"
	envStartSample = "VM_E2E_START_SAMPLES"

	defaultPlatformNS  = "cubestack-system"
	defaultUpTimeout   = 15 * time.Minute
	defaultStopTimeout = 5 * time.Minute
	defaultBootTimeout = 10 * time.Minute
	defaultCPU         = "2"
	defaultMemory      = "4Gi"
	defaultDiskSize    = "20Gi"

	namespaceRunLabel  = "e2e.cubestack.io/run"
	namespaceRunLabelV = "vm-acceptance"

	vmEnvironmentLabelKey = "ai.cubestack.io/vm-environment"
	virtLauncherLabel     = "kubevirt.io"
	virtLauncherValue     = "virt-launcher"
	sshEndpointName       = "ssh"
	sshClientKeySecretKey = "id_ed25519"
	sshPasswordSecretKey  = "password"
)

// UpTimeout is how long a VM environment gets to reach Running/Ready.
func UpTimeout() time.Duration {
	if v := os.Getenv(envUpTimeout); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return defaultUpTimeout
}

// StopTimeout is how long a stop gets to complete.
func StopTimeout() time.Duration {
	if v := os.Getenv(envStopTimeout); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return defaultStopTimeout
}

// Suite is one acceptance run against one cluster.
type Suite struct {
	Client client.Client
	Dialer Dialer

	// Namespace is this run's own namespace. Every environment in the run lives
	// in it unless a case deliberately creates a second project namespace.
	Namespace         string
	PlatformNamespace string
	ImageName         string
	AllowKind         bool
	Cluster           Cluster
	Evidence          *Evidence
	UpTimeout         time.Duration
	StopTimeout       time.Duration
	CPU               string
	Memory            string

	// Optional fixtures and capabilities for specs that are skipped on a
	// cluster without them.
	UnderlayPool string
	RoCEPool     string
	SharedPVC    string
	FailingImage string
	NoAgentImage string
	GPUImage     string

	// UpSamples and StartSamples are how many create-to-Ready and
	// Stopped-to-Running timings a timing spec records. The default 1 makes an
	// ordinary run short; the acceptance record uses 20 for a P95.
	UpSamples    int
	StartSamples int
}

// NewSuite builds a run from the ambient kubeconfig and environment.
func NewSuite() (*Suite, error) {
	c, err := NewClient()
	if err != nil {
		return nil, err
	}
	s := &Suite{
		Client:            c,
		Dialer:            Dialer{Proxy: os.Getenv(envProxy)},
		PlatformNamespace: envOr(envPlatformNS, defaultPlatformNS),
		ImageName:         os.Getenv(envImage),
		AllowKind:         os.Getenv(envAllowKind) == "1",
		UpTimeout:         UpTimeout(),
		StopTimeout:       StopTimeout(),
		CPU:               envOr(envCPU, defaultCPU),
		Memory:            envOr(envMemory, defaultMemory),
		UnderlayPool:      os.Getenv(envUnderlay),
		RoCEPool:          os.Getenv(envRoCEPool),
		SharedPVC:         os.Getenv(envSharedPVC),
		FailingImage:      os.Getenv(envFailingImg),
		NoAgentImage:      os.Getenv(envNoAgentImg),
		GPUImage:          os.Getenv(envGPUImg),
		UpSamples:         positiveInt(envUpSamples, 1),
		StartSamples:      positiveInt(envStartSample, 1),
		Evidence:          NewEvidence(os.Getenv(envEvidence)),
	}
	s.Namespace = os.Getenv(envNamespace)
	if s.Namespace == "" {
		runID := os.Getenv(envRunID)
		if runID == "" {
			runID = time.Now().Format("0102-150405")
		}
		s.Namespace = "vm-e2e-" + runID
	}
	return s, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func positiveInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

// SystemDiskSize is the default system disk size for test environments: the
// image's minimum or 20Gi, whichever is larger.
func (s *Suite) SystemDiskSize() resource.Quantity {
	size := resource.MustParse(defaultDiskSize)
	if s.Cluster.VMImage != nil && s.Cluster.VMImage.Spec.MinSystemDisk.Cmp(size) > 0 {
		return s.Cluster.VMImage.Spec.MinSystemDisk.DeepCopy()
	}
	return size
}

// Setup creates the run namespace with the run label and privileged Pod
// Security, which RDMA environments need for IPC_LOCK and host-network paths.
func (s *Suite) Setup(ctx context.Context) error {
	return s.PrepareNamespace(ctx, s.Namespace)
}

// PrepareNamespace creates a namespace with the run label and privileged PSA.
func (s *Suite) PrepareNamespace(ctx context.Context, name string) error {
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				namespaceRunLabel:                    namespaceRunLabelV,
				"pod-security.kubernetes.io/enforce": "privileged",
				"pod-security.kubernetes.io/audit":   "privileged",
				"pod-security.kubernetes.io/warn":    "privileged",
			},
		},
	}
	if err := s.Client.Create(ctx, ns); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating namespace %s: %w", name, err)
		}
		var existing corev1.Namespace
		if err := s.Client.Get(ctx, client.ObjectKey{Name: name}, &existing); err != nil {
			return fmt.Errorf("reading existing namespace %s: %w", name, err)
		}
		if existing.Labels == nil {
			existing.Labels = map[string]string{}
		}
		changed := false
		for k, v := range ns.Labels {
			if existing.Labels[k] != v {
				existing.Labels[k] = v
				changed = true
			}
		}
		if changed {
			if err := s.Client.Update(ctx, &existing); err != nil {
				return fmt.Errorf("labelling namespace %s: %w", name, err)
			}
		}
	}
	return nil
}

// RemoveNamespace deletes a namespace PrepareNamespace created.
func (s *Suite) RemoveNamespace(ctx context.Context, name string) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	return client.IgnoreNotFound(s.Client.Delete(ctx, ns))
}

// TearDown deletes every environment in the run namespace first so the
// controller's cleanup path runs, then the namespace itself.
func (s *Suite) TearDown(ctx context.Context) {
	var envs aiv1alpha1.VMEnvironmentList
	if err := s.Client.List(ctx, &envs, client.InNamespace(s.Namespace)); err == nil {
		for i := range envs.Items {
			_ = s.Client.Delete(ctx, &envs.Items[i])
		}
		if len(envs.Items) > 0 {
			time.Sleep(5 * time.Second)
		}
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: s.Namespace}}
	_ = s.Client.Delete(ctx, ns)
}
