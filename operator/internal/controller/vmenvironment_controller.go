// +kubebuilder:rbac:groups=ai.cubestack.io,resources=vmenvironments,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=ai.cubestack.io,resources=vmenvironments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=ai.cubestack.io,resources=vmenvironments/finalizers,verbs=update
// +kubebuilder:rbac:groups=ai.cubestack.io,resources=vmimages,verbs=get;list;watch
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachines,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstances,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstancemigrations,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=kubevirt.io,resources=kubevirts,verbs=get;list;watch
// +kubebuilder:rbac:groups=cdi.kubevirt.io,resources=datavolumes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cdi.kubevirt.io,resources=datavolumes/source,verbs=create
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=listenersets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=tcproutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=udproutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get
// +kubebuilder:rbac:groups=ipam.cubestack.io,resources=ipclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=ipam.cubestack.io,resources=ippools,verbs=get;list
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GehirnInc/crypt/sha512_crypt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilversion "k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// vmPollInterval re-checks an environment whose progress is reported by an
	// object the controller does not watch: the image's golden disk, or a kind
	// the cluster does not serve at startup.
	vmPollInterval = 30 * time.Second

	// vmStopPollInterval re-checks a stop during its graceful window, so a
	// wedged guest is force-stopped close to the configured grace rather than
	// at the next periodic poll.
	vmStopPollInterval = 10 * time.Second

	// vmSSHProbeTimeout bounds the connection check to the guest's sshd. It is
	// short because the probe holds a pass: an unreachable channel is the answer,
	// not a delay the user waits out.
	vmSSHProbeTimeout = 2 * time.Second

	// kubeVirtVersionFloor is the oldest KubeVirt whose VMI sync deadline does
	// not strand large guests "Running with no IP" (design §4.10).
	kubeVirtVersionFloor = "1.10.0"

	// vmGuestUserLabelValue names the KubeVirt installation the preflight
	// reads its version from.
	defaultKubeVirtNamespace = "kubevirt"
	defaultKubeVirtName      = "kubevirt"

	// defaultVMDiskStorageClass is the installer-shipped class for VM disks:
	// RBD Block with exclusive-lock, so the same claim can be attached on
	// another node.
	defaultVMDiskStorageClass = "ceph-rbd-ephemeral"

	// defaultVMDNS is the platform's cluster DNS service address. A guest on
	// the pod network reaches it through masquerade; leaving DNS to DHCP is
	// what leaves a guest "with an IP that cannot resolve names".
	defaultVMDNS = "10.233.0.3"

	// defaultVMNTP is the time source default; an operator overrides it to
	// match the environment the cluster runs in.
	defaultVMNTP = "ntp.aliyun.com"

	// defaultVMClusterServiceCIDR and defaultVMClusterPodCIDR are the cluster's
	// own ranges: where every client that dials the guest's console, sshd or
	// published ports lives, and where the DNS service the platform names as the
	// guest's resolver sits (::defaultVMDNS). They are the default of
	// ::VMEnvironmentControllerConfig.ClusterCIDRs, which an install whose
	// cluster was built with other ranges overrides.
	defaultVMClusterServiceCIDR = "10.233.0.0/18"
	defaultVMClusterPodCIDR     = "10.233.64.0/18"

	// defaultVMHTTPPort is the Gateway's HTTP listener port console routes are
	// served on, matching the DevEnvironment controller's default.
	defaultVMHTTPPort int32 = 80

	// defaultVMConsoleProxyNamespace and defaultVMConsoleProxyName locate the
	// vm-console-proxy Deployment and Service. The chart installs them in the
	// release namespace under the fixed name the kustomize namePrefix gives them.
	defaultVMConsoleProxyNamespace = "cubestack-system"
	defaultVMConsoleProxyName      = "cubestack-vm-console-proxy"

	// defaultVMRebuildTimeout is how long a guest may stay unscheduled after its
	// node was lost before the environment escalates to Failed (design §4.7).
	defaultVMRebuildTimeout = 15 * time.Minute
)

// VMEnvironmentControllerConfig is the controller's configuration: the gateway
// the SSH endpoint is published on, the pool it draws from, the storage class
// the system disk is cloned onto, and the guest's DNS and time sources together
// with the cluster ranges its pod interface routes when an underlay takes the
// default route.
type VMEnvironmentControllerConfig struct {
	GatewayName               string
	GatewayNamespace          string
	GatewayDataplaneNamespace string
	GatewayIP                 string
	L4PortRangeStart          int32
	L4PortRangeEnd            int32
	DiskStorageClass          string
	StopGrace                 time.Duration
	BootTimeout               time.Duration
	RebuildTimeout            time.Duration
	DNSServers                []string
	NTPServers                []string
	ClusterCIDRs              []string
	// DNSServersConfigured, NTPServersConfigured and ClusterCIDRsConfigured
	// distinguish an operator's explicit list from an unset one. An explicitly
	// empty list is a setting — an empty DNS or NTP list leaves the guest's own
	// resolver or time configuration alone, and an empty CIDR list states that the
	// guest needs no routes beyond the answers its interfaces are configured from
	// — while an unset one takes the platform default.
	DNSServersConfigured   bool
	NTPServersConfigured   bool
	ClusterCIDRsConfigured bool
	KubeVirtNamespace      string
	KubeVirtName           string
	// HTTPPort is the Gateway listener port the console HTTPRoute is served on.
	HTTPPort int32
	// ConsoleProxyNamespace and ConsoleProxyName locate the console proxy's
	// Deployment and Service, which the console HTTPRoute points at.
	ConsoleProxyNamespace string
	ConsoleProxyName      string
	// RoCEResource is the extended resource the SR-IOV node policy advertises
	// for the RoCE VFs, and RoCENetwork is the namespace-qualified shared NAD
	// those VFs back.
	RoCEResource string
	RoCENetwork  string
	// GPUModelLabel, when non-empty, overrides the node label key each GPU
	// vendor's model is matched against. Empty uses the vendor's own label.
	GPUModelLabel string
}

// defaulted fills the settings an unset configuration leaves at their
// documented defaults.
func (c VMEnvironmentControllerConfig) defaulted() VMEnvironmentControllerConfig {
	if c.GatewayNamespace == "" {
		c.GatewayNamespace = "envoy-gateway-system"
	}
	if c.L4PortRangeStart == 0 {
		c.L4PortRangeStart = 20000
	}
	if c.L4PortRangeEnd == 0 {
		c.L4PortRangeEnd = 20999
	}
	if c.DiskStorageClass == "" {
		c.DiskStorageClass = defaultVMDiskStorageClass
	}
	if c.StopGrace == 0 {
		c.StopGrace = 120 * time.Second
	}
	if c.BootTimeout == 0 {
		c.BootTimeout = 10 * time.Minute
	}
	if c.RebuildTimeout == 0 {
		c.RebuildTimeout = defaultVMRebuildTimeout
	}
	if !c.DNSServersConfigured {
		c.DNSServers = []string{defaultVMDNS}
	}
	if !c.NTPServersConfigured {
		c.NTPServers = []string{defaultVMNTP}
	}
	if !c.ClusterCIDRsConfigured {
		c.ClusterCIDRs = []string{defaultVMClusterServiceCIDR, defaultVMClusterPodCIDR}
	}
	if c.KubeVirtNamespace == "" {
		c.KubeVirtNamespace = defaultKubeVirtNamespace
	}
	if c.KubeVirtName == "" {
		c.KubeVirtName = defaultKubeVirtName
	}
	if c.HTTPPort == 0 {
		c.HTTPPort = defaultVMHTTPPort
	}
	if c.ConsoleProxyNamespace == "" {
		c.ConsoleProxyNamespace = defaultVMConsoleProxyNamespace
	}
	if c.ConsoleProxyName == "" {
		c.ConsoleProxyName = defaultVMConsoleProxyName
	}
	if c.RoCEResource == "" {
		c.RoCEResource = defaultVMRoCEResource
	}
	if c.RoCENetwork == "" {
		c.RoCENetwork = defaultVMRoCENetwork
	}
	return c
}

// portPool is the allocator's view of this controller's configuration.
func (c VMEnvironmentControllerConfig) portPool() portPoolConfig {
	return portPoolConfig{
		GatewayName:               c.GatewayName,
		GatewayNamespace:          c.GatewayNamespace,
		GatewayDataplaneNamespace: c.GatewayDataplaneNamespace,
		L4PortRangeStart:          c.L4PortRangeStart,
		L4PortRangeEnd:            c.L4PortRangeEnd,
	}
}

// VMEnvironmentReconciler runs the VM environment loop: the spec gate, the
// system-disk clone, the SSH credentials and cloud-init Secret, the
// VirtualMachine and its Service, start/stop/restart, the console and
// application port publication, and the status aggregation. Data disks,
// underlay, RoCE, the console and application ports are delivered; InfiniBand
// and passthrough devices belong to later stories; their spec fields are
// refused until then rather than silently ignored.
type VMEnvironmentReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Config VMEnvironmentControllerConfig
	// Recorder emits lifecycle Events. Wired from the manager when nil.
	Recorder events.EventRecorder
	// APIReader reads through to the API server. Port allocation depends on it
	// (see portAllocator.usedPorts). Wired from the manager when nil.
	APIReader client.Reader
	// RESTMapper answers whether the cluster serves the kinds whose CRDs may
	// be absent. Wired from the manager in SetupWithManager.
	RESTMapper meta.RESTMapper
	// SSHProbe checks the guest's SSH channel at the given address. Nil dials
	// it; tests replace it so no socket is needed.
	SSHProbe func(ctx context.Context, address string) error
	// ports is the shared Gateway L4 allocator; see sharedPortAllocator.
	ports *portAllocator
}

// Reconcile drives one pass. Status is written on every pass, including the
// passes that return an error: a failed step that left status untouched is
// invisible to the user (::recordVMStepFailure).
func (r *VMEnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var env aiv1alpha1.VMEnvironment
	if err := r.Get(ctx, req.NamespacedName, &env); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// A deleting environment gets its own pass: the cleanup order, the
	// Terminating status and the finalizer removal are driven by
	// ::finalizeVMEnvironment, and nothing downstream may render or stop
	// anything for a doomed object.
	if env.DeletionTimestamp != nil {
		return r.finalizeVMEnvironment(ctx, &env)
	}

	// Resolve the names of the objects that may still carry the unbounded
	// pre-bound name once, before any lookup in the pass reads them. The
	// resolution lives on the in-memory copy only and is re-read on every pass.
	if err := r.resolveDerivedNames(ctx, &env); err != nil {
		return ctrl.Result{}, err
	}
	// The finalizer goes on before any derived object exists, so a delete that
	// lands mid-pass cannot race the cleanup away.
	if err := r.ensureVMFinalizer(ctx, &env); err != nil {
		// A delete can land between the read above and this patch. Without the
		// finalizer the object is then gone at once, and there is nothing left to
		// protect: the next pass has nothing to do.
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	desired := env.DeepCopy()
	desired.Status.ObservedGeneration = env.Generation

	result, reconcileErr := r.reconcile(ctx, &env, desired)
	if reconcileErr != nil {
		// A failed pass must not persist the node the ordinary observation
		// cleared before the failing step: an empty stored node with no rebuild
		// marker would hide the node failure from the retry.
		desired.Status.Node = env.Status.Node
	}

	// Once the pass has rendered and observed the guest, a missing or moved
	// instance after a node failure is checked for a rebuild: its system disk,
	// its replacement node, and the rebuild deadline (design §4.7). A failed
	// step above already recorded its failure; the rebuild check only runs on a
	// clean pass.
	var rebuild vmRebuildOutcome
	if reconcileErr == nil {
		result, rebuild, reconcileErr = r.reconcileVMRebuild(ctx, &env, desired, result, time.Now())
		if reconcileErr != nil {
			result, _ = r.recordVMStepFailure(desired, reconcileErr)
		}
	}

	// A Stopped event needs to know whether a guest exists. Resolve that before
	// the status write: if the answer is unknown, committing Stopped now would
	// skip the event for good, because the next pass reads Stopped as the old
	// phase.
	provisioned, err := r.vmWasProvisioned(ctx, &env, desired)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The status write is the pass's record of what it saw. It runs even when a
	// step failed, so the failure is on the object rather than only in the log.
	// It carries the version the pass's read copy ended at: a step may have written
	// the environment's own metadata — the duplicate-address record
	// (::recordVMDuplicateAddress) — which advances the stored object's version, and
	// the copy this pass has been updating would then be refused as a conflict.
	desired.ResourceVersion = env.ResourceVersion
	if !apiequality.Semantic.DeepEqual(env.Status, desired.Status) {
		if err := r.Status().Update(ctx, desired); err != nil {
			return ctrl.Result{}, err
		}
	}
	// Emitted only once the transition is stored: a failed write leaves the old
	// status in place, and the retry would announce the same transition again.
	// It runs before the rebuild cleanup: a failed cleanup must not discard
	// these transitions, which the stored status already makes unannounceable
	// on the retry.
	r.emitVMTransition(&env, desired, provisioned)
	// Clear the rebuild marker only after the completion is stored: if the
	// status write above failed, the retry still sees the active rebuild and
	// reproduces the Rebuilt outcome instead of losing it.
	if rebuild.clearRebuildState {
		if err := r.writeVMRebuildState(ctx, &env, "", "", ""); err != nil {
			return ctrl.Result{}, err
		}
	}
	r.emitVMRebuildOutcome(&env, rebuild)
	return result, reconcileErr
}

// reconcile carries out one pass, mutating desired.Status as it observes.
func (r *VMEnvironmentReconciler) reconcile(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment) (ctrl.Result, error) {
	cfg := r.Config.defaulted()
	now := time.Now()
	mirrorConsoleSessionAt(env, desired)

	// The derived objects are read once, here: the spec gate, the lifecycle and
	// the status aggregation all decide on the same snapshot.
	image, vm, vmi, dv, err := r.readVMObjects(ctx, env)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The data disks are resolved before the gate: the disk rules (shrink, a
	// change while running) read claim sizes, and the renderer and cloud-init
	// both need the same resolved set.
	disks, err := r.vmDataDiskAttachments(ctx, env)
	if err != nil {
		return ctrl.Result{}, err
	}
	systemClaim, err := r.currentVMClaim(ctx, env.Namespace, vmRootDiskName(env))
	if err != nil {
		return ctrl.Result{}, err
	}

	// The rules are evaluated top-down, as the design orders them: a blocking
	// spec finding outranks a name conflict, and a stopped environment is
	// Stopped whatever else stands in its way.
	handled, err := r.vmSpecGate(ctx, env, desired, image, vm, dv, vmi, systemClaim, disks, cfg, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if handled {
		return ctrl.Result{RequeueAfter: vmPollInterval}, nil
	}

	// Objects the environment owns but the current spec no longer wants go
	// before the new shape is rendered. A pass the gate stopped never reaches
	// here, so a name conflict deletes nothing. A data disk's claim is deferred
	// while a VMI still exists: the guest may be shutting down and still hold it.
	if err := r.collectVMOrphans(ctx, env, vmi != nil); err != nil {
		return r.recordVMStepFailure(desired, err)
	}

	// The address gate inside reads the pass's own decision to have the guest run
	// rather than the spec: the stop half of a restart asks for a halted guest while
	// the spec still says running, and the deadline of a stop in flight is enforced
	// below the gate (::reconcileStop), which returning at the gate would skip. The
	// decision needs the disks the platform and storage step resolves, so the step
	// makes it where they are in hand (::reconcilePlatformStorageAndNetwork).
	platform, storage, disks, roce, nodes, result, handled, err := r.reconcilePlatformStorageAndNetwork(
		ctx, env, desired, image, dv, disks, cfg, vm, vmi, now)
	if handled {
		return result, err
	}
	roceAttachment := vmRoCEAttachmentFor(env, cfg, roce)

	// Cloud-init's credentials. A missing Secret the spec references waits for
	// the user to create it; nothing below is rendered, and an existing VM is
	// left alone, so the environment heals once the Secret appears. A stop is
	// the exception: it needs no credentials, so a guest that is meant to be
	// down is taken down even while one is missing.
	keys, assetsBlocked, err := r.reconcileSSHKeyMaterial(ctx, env, desired)
	if err != nil {
		return ctrl.Result{}, err
	}
	passwordHash, passwordBlocked, err := r.reconcileSSHPassword(ctx, env, desired)
	if err != nil {
		return ctrl.Result{}, err
	}
	if assetsBlocked == nil {
		assetsBlocked = passwordBlocked
	}
	if assetsBlocked != nil {
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionAssetsReady, false,
			assetsBlocked.reason, assetsBlocked.message)
		if env.Spec.Running {
			setVMPhase(&desired.Status, aiv1alpha1.VMPhasePending, assetsBlocked.reason, assetsBlocked.message)
			desired.Status.Endpoints = nil
			setVMReadyCondition(&desired.Status, desired.Status.Phase.Name)
			return ctrl.Result{RequeueAfter: vmPollInterval}, nil
		}
	} else {
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionAssetsReady, true, reasonReady, "The referenced credentials are available")
		if err := r.applyCloudInit(ctx, env, keys, passwordHash, cfg, disks, roceAttachment); err != nil {
			return r.recordVMStepFailure(desired, err)
		}
	}

	// Lifecycle decisions are made from the VM as stored, before the desired
	// object is written: a restart is a stop this pass and a start the next,
	// and the timestamp it records is what keeps it from repeating. The stop
	// clock starts at the write, not at the pass, or a long pass would count
	// against the guest's graceful window.
	restartProcessedBefore := ""
	if vm != nil {
		restartProcessedBefore = vm.GetAnnotations()[vmRestartProcessedAnnotation]
	}
	running, processed, stopRequested := vmRunningDecision(env, vm, vmi, time.Now())

	// The record is gone while an instance it started survives, and the disks that
	// instance carries are not the spec's. The render below can only write the spec,
	// so the recreated record must not claim them as the set the guest runs: the
	// disks the instance carries are recorded instead, and the guest is stopped
	// here, so that the change lands only after the stop the user asks for
	// (::vmUnrecordedDiskChange).
	unrecorded, running, stopRequested := vmUnrecordedDiskChange(env, vm, vmi, disks, running, stopRequested, now)

	systemDiskShared := vmSystemDiskShared(systemClaim)
	cpuCompatible := vmCPUMigrationCompatible(nodes, env, cfg, vmi)
	migratable, _, _ := vmLiveMigratable(systemDiskShared, disks,
		vmHasPassthroughDevices(env, roceAttachment) || vmInstanceHasPassthroughDevices(vmi), cpuCompatible)
	vmDesired := newVirtualMachineForGuestWithMigration(env, running, disks, cfg.DNSServers, cfg.ClusterCIDRs, roceAttachment,
		migratable, cfg.GPUModelLabel)
	annotations := vmControllerAnnotations(vmDesired.GetAnnotations(), processed, stopRequested)
	vmDesired.SetAnnotations(vmRecoveredRecordAnnotations(annotations, vmi, unrecorded))
	if err := r.applyVirtualMachine(ctx, env, vm, vmDesired); err != nil {
		return r.recordVMStepFailure(desired, err)
	}
	if vm != nil && running && processed != "" && processed != restartProcessedBefore {
		// The start half of a restart was issued this pass: the record already
		// existed, so this is not a first start.
		r.recordVMRestarted(env)
	}

	serviceErr := r.applyVMGuestService(ctx, env)

	// The guest's own state is observed after the lifecycle write, so a stop
	// applied this pass is reflected at once.
	vm, vmi, err = r.readGuest(ctx, env)
	if err != nil {
		return ctrl.Result{}, err
	}
	vmi, stopRecorded, err := r.reconcileStop(ctx, env, desired, vm, vmi, running, stopRequested, cfg, now)
	if err != nil {
		return r.recordVMStepFailure(desired, err)
	}
	if serviceErr != nil {
		return r.recordVMStepFailure(desired, serviceErr)
	}
	launcher, err := r.vmLauncherFaultState(ctx, env, vmi)
	if err != nil {
		return r.recordVMStepFailure(desired, err)
	}
	ssh := r.vmSSHChannelState(ctx, env, vmi)

	// Route publication. It runs for a stopped environment too: keeping the
	// listener and route in place is what keeps the address the user was given
	// stable across a stop (the endpoint list itself is withheld).
	route, err := r.reconcileVMRoutes(ctx, env, cfg)
	if err != nil {
		return r.recordVMStepFailure(desired, err)
	}
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, route.ready, route.reason, route.message)

	// Observation and aggregation. The observation is re-derived from the
	// refreshed instance, while the CPU verdict stays the pass's node snapshot.
	migratable, migratableReason, migratableMessage := vmLiveMigratable(systemDiskShared, disks,
		vmHasPassthroughDevices(env, roceAttachment) || vmInstanceHasPassthroughDevices(vmi), cpuCompatible)
	migratableMessage = vmEvictionStrategyNote(vmi, migratable, migratableMessage)
	state := vmRuntimeState{
		vm:                    vm,
		vmi:                   vmi,
		nodes:                 nodes,
		launcher:              launcher,
		ssh:                   ssh,
		storagePhase:          storage.phase,
		storageMessage:        storage.message,
		resizing:              storage.resizing,
		liveMigratable:        migratable,
		liveMigratableReason:  migratableReason,
		liveMigratableMessage: migratableMessage,
		platformPending:       !platform.ready && !platform.fatal,
		platformFatal:         platform.fatal,
		assetsBlocked:         assetsBlocked,
		guestAgentExpected:    image != nil && image.Spec.GuestAgent,
		bootTimeout:           cfg.BootTimeout,
		now:                   now,
	}
	return r.observeAndPublish(ctx, desired, env, state, route, storage.ready, stopRecorded)
}

// vmSpecGate evaluates the spec findings and the name conflict, records their
// verdict on Accepted and the phase, and reports whether the pass stops here.
// A stopped environment is not failed by a refused spec, but Accepted still
// says why the spec cannot be applied. A guest the controller had left running
// is quarantined when the spec is refused or the environment is stopped: this
// pass returns before the lifecycle, which is what would otherwise stop it.
// The stop that quarantine performs is finished here too, because that same
// return would otherwise leave it without its deadline.
func (r *VMEnvironmentReconciler) vmSpecGate(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	image *aiv1alpha1.VMImage, vm, dv, vmi *unstructured.Unstructured, systemClaim *corev1.PersistentVolumeClaim,
	disks []vmDataDiskAttachment, cfg VMEnvironmentControllerConfig, now time.Time,
) (bool, error) {
	findings := vmSpecFindingsWithGuest(env, image, dv, systemClaim, vm, disks, vmi)
	conflictErr := r.checkNameConflicts(ctx, env, dv)
	var conflict vmNameConflict
	conflicted := conflictErr != nil && nameConflictOf(conflictErr, &conflict)
	if conflictErr != nil && !conflicted {
		return r.vmConflictReadFailure(ctx, env, desired, vm, vmi, disks, cfg, now, conflictErr)
	}
	if len(findings) == 0 && !conflicted {
		poolFindings, err := r.vmPortPoolFindings(ctx, env, cfg)
		if err != nil {
			if vmEffectiveRunning(env, vm, vmi, disks, now) {
				return false, err
			}
			// A stop must not wait on a port-pool read: the rest of the pass
			// writes running=false and enforces any stop deadline in flight.
			poolFindings = nil
		}
		findings = append(findings, poolFindings...)
	}
	if len(findings) == 0 && !conflicted {
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionAccepted, true,
			"Accepted", vmAcceptedConditionMessage(env, cfg))
		// The refusal no longer applies — the disks were reverted or the
		// environment stopped — and this pass applies the template that lifts
		// it. Clearing the latch here keeps it from refusing a later
		// stopped-to-running disk edit (::vmRefusalLifted).
		if vmRefusalLifted(env, vm, disks) {
			if err := r.clearVMAnnotations(ctx, vm, vmDiskChangeRefusedAnnotation,
				vmInstanceDataDiskSignatureAnnotation); err != nil {
				return false, err
			}
		}
		return false, nil
	}

	if len(findings) > 0 {
		return true, r.refuseVMFindings(ctx, env, desired, vm, vmi, disks, findings, cfg, now)
	}
	reason, message := vmReasonNameConflict, conflict.message
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionAccepted, false, reason, message)
	if env.Spec.Running {
		setVMPhase(&desired.Status, aiv1alpha1.VMPhaseFailed, reason, message)
		setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseFailed)
	} else {
		setVMPhase(&desired.Status, aiv1alpha1.VMPhaseStopped, "Stopped", "The environment is stopped")
		setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseStopped)
	}
	// The phase leaves Running, and an endpoint is a promise that something
	// answers. Withhold the published addresses; the route and the allocated
	// port stay, so a later start reuses the same address.
	desired.Status.Endpoints = nil
	if vmi == nil {
		desired.Status.Stopping = false
	}
	// The pass stops here, before the lifecycle, so a guest still marked running
	// is withdrawn now: the user asked for a stop, or the spec is refused. A VM
	// this environment does not own is left alone — the conflict path is what
	// reports it. The effective running decision is used rather than the spec,
	// because the stop half of a restart still says running while the guest is
	// meant to halt this pass.
	if !vmEffectiveRunning(env, vm, vmi, disks, now) {
		if err := r.writeStoppedVMRecord(ctx, env, vm, vmi, disks, cfg); err != nil {
			return false, err
		}
		if err := r.quarantineVM(ctx, env, vm, false, now); err != nil {
			return false, err
		}
		// The quarantine asks the guest to stop, and this is the only pass that
		// can: the return below skips the lifecycle, including the force-stop
		// deadline. A guest that ignores the graceful window must still go down
		// before the refused spec can be applied, so the stop is finished here.
		if err := r.finishQuarantinedVMStop(ctx, env, desired, vmi, cfg, now); err != nil {
			return false, err
		}
	}
	return true, nil
}

// vmConflictReadFailure handles a name-conflict check that could not read one
// of the environment's objects. A start reports the read error, because the
// conflict check must pass before anything is applied. A stop must not wait on
// the read: the guest is withdrawn and its stop deadline enforced, and the
// error is still returned so the pass retries and applies nothing meanwhile.
// When the VM record is gone while its instance survives, the stopped record
// that dates the deadline is written here, since the lifecycle that would
// normally recreate it never runs on this path.
func (r *VMEnvironmentReconciler) vmConflictReadFailure(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	vm, vmi *unstructured.Unstructured, disks []vmDataDiskAttachment, cfg VMEnvironmentControllerConfig, now time.Time,
	readErr error,
) (bool, error) {
	if vmEffectiveRunning(env, vm, vmi, disks, now) {
		return false, readErr
	}
	if err := r.withdrawVMForStop(ctx, env, desired, vm, vmi, disks, cfg, now); err != nil {
		return false, err
	}
	return false, readErr
}

// withdrawVMForStop takes a guest down when a pass has to stop before the
// lifecycle — because a read it needs failed — while the effective decision is
// to stop. It writes the stopped record, quarantines the guest and enforces any
// stop deadline in flight, so an in-flight stop still reaches its deadline.
func (r *VMEnvironmentReconciler) withdrawVMForStop(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	vm, vmi *unstructured.Unstructured, disks []vmDataDiskAttachment, cfg VMEnvironmentControllerConfig, now time.Time,
) error {
	if !env.Spec.Running {
		setVMPhase(&desired.Status, aiv1alpha1.VMPhaseStopped, "Stopped", "The environment is stopped")
		setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseStopped)
	}
	desired.Status.Endpoints = nil
	if vmi == nil {
		desired.Status.Stopping = false
	}
	if err := r.writeStoppedVMRecord(ctx, env, vm, vmi, disks, cfg); err != nil {
		return err
	}
	if err := r.quarantineVM(ctx, env, vm, false, now); err != nil {
		return err
	}
	return r.finishQuarantinedVMStop(ctx, env, desired, vmi, cfg, now)
}

// vmEffectiveRunning folds the unrecorded-disk-change recovery stop into the
// running decision, so every pre-lifecycle branch agrees with the lifecycle
// about whether this pass starts a guest or stops one.
func vmEffectiveRunning(env *aiv1alpha1.VMEnvironment, vm, vmi *unstructured.Unstructured,
	disks []vmDataDiskAttachment, now time.Time,
) bool {
	running, _, stopRequested := vmRunningDecision(env, vm, vmi, now)
	_, running, _ = vmUnrecordedDiskChange(env, vm, vmi, disks, running, stopRequested, now)
	return running
}

// writeStoppedVMRecord recreates the stopped VirtualMachine record of an owned
// instance whose record disappeared. It carries the stop clock and, when the
// instance ran different disks than the spec, the instance's recorded set, so
// the stop deadline can be enforced and the unrecorded change is kept. The
// clock is stamped at the write, not at the pass start, so a long pass cannot
// eat into the guest's graceful window.
func (r *VMEnvironmentReconciler) writeStoppedVMRecord(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vm, vmi *unstructured.Unstructured, disks []vmDataDiskAttachment, cfg VMEnvironmentControllerConfig,
) error {
	if vm != nil || !vmInstanceOwned(vmi) {
		return nil
	}
	writeNow := time.Now()
	running, processed, stopRequested := vmRunningDecision(env, vm, vmi, writeNow)
	unrecorded, running, stopRequested := vmUnrecordedDiskChange(env, vm, vmi, disks, running, stopRequested, writeNow)
	if running {
		return nil
	}
	desiredVM := newVirtualMachineForGuest(env, false, disks, cfg.DNSServers, cfg.ClusterCIDRs, nil,
		vmHasPassthroughDevices(env, nil) || vmInstanceHasPassthroughDevices(vmi), cfg.GPUModelLabel)
	annotations := vmControllerAnnotations(desiredVM.GetAnnotations(), processed, stopRequested)
	desiredVM.SetAnnotations(vmRecoveredRecordAnnotations(annotations, vmi, unrecorded))
	return r.applyVirtualMachine(ctx, env, nil, desiredVM)
}

// applyVMGuestService writes the guest Service when the spec needs one. The
// stop deadline is enforced even when this write fails: the caller keeps the
// error, runs reconcileStop, and returns it afterwards.
func (r *VMEnvironmentReconciler) applyVMGuestService(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	if !vmServiceNeeded(env) {
		return nil
	}
	return r.applyVMSSHService(ctx, env)
}

// refuseVMFindings records a refused spec on the environment, withdraws its
// published endpoints and stops any guest still marked running. The spec gate
// and the pre-start port reservation share it, so a finding carries the same
// verdict wherever it is discovered. A refused disk change is latched: the stop
// this does is what would otherwise erase the evidence that the guest ran the
// old disks.
func (r *VMEnvironmentReconciler) refuseVMFindings(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	vm, vmi *unstructured.Unstructured, disks []vmDataDiskAttachment, findings []vmSpecFinding,
	cfg VMEnvironmentControllerConfig, now time.Time,
) error {
	reason, message := findings[0].reason, vmFindingsMessage(findings)
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionAccepted, false, reason, message)
	if env.Spec.Running {
		setVMPhase(&desired.Status, aiv1alpha1.VMPhaseFailed, reason, message)
		setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseFailed)
	} else {
		setVMPhase(&desired.Status, aiv1alpha1.VMPhaseStopped, "Stopped", "The environment is stopped")
		setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseStopped)
	}
	// The phase leaves Running, and an endpoint is a promise that something
	// answers. Withhold the published addresses; the route and the allocated
	// port stay, so a later start reuses the same address.
	desired.Status.Endpoints = nil
	if vmi == nil {
		desired.Status.Stopping = false
	}
	if err := r.writeStoppedVMRecord(ctx, env, vm, vmi, disks, cfg); err != nil {
		return err
	}
	if err := r.quarantineVM(ctx, env, vm, hasVMFinding(findings, reasonStopRequiredForDiskChange), now); err != nil {
		return err
	}
	// The quarantine asks the guest to stop, and the pass that found the
	// finding does not run the lifecycle, including the force-stop deadline.
	// A guest that ignores the graceful window must still go down before the
	// refused spec can be applied, so the stop is finished here.
	return r.finishQuarantinedVMStop(ctx, env, desired, vmi, cfg, now)
}

// hasVMFinding reports whether the findings include the given reason.
func hasVMFinding(findings []vmSpecFinding, reason string) bool {
	for _, finding := range findings {
		if finding.reason == reason {
			return true
		}
	}
	return false
}

// observeAndPublish derives the phase from the objects below the environment,
// publishes the conditions and endpoints that follow from it, and returns the
// requeue the resulting phase asks for.
func (r *VMEnvironmentReconciler) observeAndPublish(ctx context.Context, desired, env *aiv1alpha1.VMEnvironment,
	state vmRuntimeState, route vmRouteState, storageReady, stopRecorded bool,
) (ctrl.Result, error) {
	phase, reason, message := deriveVMPhase(env, state)
	setVMPhase(&desired.Status, phase, reason, message)

	scheduled := state.vmi != nil && vmiNode(state.vmi) != ""
	scheduledReason, scheduledMessage := "Scheduled", "The guest has been placed on a node"
	switch {
	case state.vmi == nil:
		// KubeVirt has not created the pod that runs the guest yet.
		scheduledReason, scheduledMessage = "PodNotCreated", "The guest's pod has not been created"
	case !scheduled:
		scheduledReason, scheduledMessage = "NotScheduled", "The guest has not been placed on a node"
	}
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionPodScheduled, scheduled, scheduledReason, scheduledMessage)
	if state.vmi == nil {
		desired.Status.Node = ""
	} else {
		desired.Status.Node = vmiNode(state.vmi)
	}
	if err := r.recordVMNodeHostname(ctx, env, desired.Status.Node, state.nodes); err != nil {
		return ctrl.Result{}, err
	}
	setGuestReadyCondition(&desired.Status, env, state.vmi, state.guestAgentExpected, state.ssh, phase)
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionLiveMigratable,
		state.liveMigratable, state.liveMigratableReason, state.liveMigratableMessage)
	setVMReadyCondition(&desired.Status, phase)
	desired.Status.Endpoints = vmEndpoints(env, phase, route)

	if err := r.reconcileVMMigration(ctx, env, desired, state); err != nil {
		return ctrl.Result{}, err
	}
	if vmMigrationInProgress(desired.Status.Migration) {
		// The migration watch wakes the pass on a phase change; the poll is the
		// fallback for a missed event and keeps a migration from wedging.
		return ctrl.Result{RequeueAfter: vmPollInterval}, nil
	}
	if state.resizing {
		// No event announces the CSI finishing a volume expansion, so the pass
		// that reported Resizing comes back to observe the new capacity.
		return ctrl.Result{RequeueAfter: vmPollInterval}, nil
	}
	if phase == aiv1alpha1.VMPhasePending || phase == aiv1alpha1.VMPhaseFailed || !storageReady {
		return ctrl.Result{RequeueAfter: vmPollInterval}, nil
	}
	if vmSSHEnabled(env) && state.ssh.probed {
		// The channel is re-probed on the poll, reachable or not: no event
		// announces an sshd that starts, stops or crashes, and Ready must not
		// stay true on an observation nothing refreshed.
		return ctrl.Result{RequeueAfter: vmPollInterval}, nil
	}
	if desired.Status.Stopping {
		return ctrl.Result{RequeueAfter: vmStopPollInterval}, nil
	}
	if stopRecorded {
		// The stop is stored this pass; a later one clears the VM's markers.
		return ctrl.Result{RequeueAfter: vmStopPollInterval}, nil
	}
	if state.guestAgentExpected && state.vmi != nil && !vmiAgentConnected(state.vmi) {
		// Nothing else wakes the controller when the agent never connects, and
		// the boot deadline is only ever evaluated on a pass.
		return ctrl.Result{RequeueAfter: vmPollInterval}, nil
	}
	if !route.ready {
		// Publication can fail on a condition no event announces — the pool is
		// full, the gateway has no address — so it is retried on the poll.
		return ctrl.Result{RequeueAfter: vmPollInterval}, nil
	}
	return ctrl.Result{}, nil
}

// readVMObjects reads the objects a pass decides on. They are read once so the
// spec gate, the lifecycle and the status aggregation all see one snapshot.
func (r *VMEnvironmentReconciler) readVMObjects(ctx context.Context, env *aiv1alpha1.VMEnvironment) (
	*aiv1alpha1.VMImage, *unstructured.Unstructured, *unstructured.Unstructured, *unstructured.Unstructured, error,
) {
	image, err := r.vmImage(ctx, env)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	vm, vmi, err := r.readGuest(ctx, env)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	dv, err := r.currentSystemDisk(ctx, env)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return image, vm, vmi, dv, nil
}

// resolveDerivedNames resolves, once per pass, the names of the data and
// identity objects that may still exist under the unbounded pre-bound name
// (::lookupDerivedName). The resolution is carried on the in-memory copy's
// annotations, so every helper and renderer in the pass names the object the
// cluster already has; it is never persisted and every pass re-reads the
// cluster. A role the current spec does not ask the platform to mint is left
// unresolved: its helper falls back to the bounded derivation, which is also
// what cleanup and orphan sweeps expect for the objects they do not create.
func (r *VMEnvironmentReconciler) resolveDerivedNames(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	if env.Annotations == nil {
		env.Annotations = map[string]string{}
	}
	secretObj := func() client.Object { return &corev1.Secret{} }
	claimObj := func() client.Object { return &corev1.PersistentVolumeClaim{} }

	root, err := lookupDerivedName(ctx, reader, env.Namespace, env.Name, vmRootDiskSuffix,
		func() client.Object { return newDataVolumeObject() }, claimObj)
	if err != nil {
		return err
	}
	env.Annotations[vmResolvedRootDiskAnnotation] = root

	cloudInit, err := lookupDerivedName(ctx, reader, env.Namespace, env.Name, vmCloudInitSuffix, secretObj)
	if err != nil {
		return err
	}
	env.Annotations[vmResolvedCloudInitAnnotation] = cloudInit

	if vmSSHEnabled(env) && (env.Spec.SSH == nil || env.Spec.SSH.AuthorizedKeysSecret == nil) {
		name, err := lookupDerivedName(ctx, reader, env.Namespace, env.Name, vmSSHClientKeySuffix, secretObj)
		if err != nil {
			return err
		}
		env.Annotations[vmResolvedSSHClientKeyAnnotation] = name
	}
	if vmSSHEnabled(env) && env.Spec.SSH != nil && env.Spec.SSH.PasswordAuth != nil &&
		env.Spec.SSH.PasswordAuth.PasswordSecret == nil {
		name, err := lookupDerivedName(ctx, reader, env.Namespace, env.Name, vmSSHPasswordSuffix, secretObj)
		if err != nil {
			return err
		}
		env.Annotations[vmResolvedSSHPasswordAnnotation] = name
	}

	claims := make(map[string]string, len(env.Spec.DataDisks))
	for _, disk := range env.Spec.DataDisks {
		if disk.Type != aiv1alpha1.VMDataDiskBlock || disk.Size == nil {
			continue
		}
		name, err := lookupDerivedName(ctx, reader, env.Namespace, env.Name, vmDataDiskInfix+disk.Name, claimObj)
		if err != nil {
			return err
		}
		claims[disk.Name] = name
	}
	if len(claims) > 0 {
		raw, err := json.Marshal(claims)
		if err != nil {
			return err
		}
		env.Annotations[vmResolvedDataDiskClaimsAnnotation] = string(raw)
	}
	return nil
}

// readGuest re-reads the VirtualMachine and the running instance as they stand
// now, nil when KubeVirt has neither.
func (r *VMEnvironmentReconciler) readGuest(ctx context.Context, env *aiv1alpha1.VMEnvironment) (*unstructured.Unstructured, *unstructured.Unstructured, error) {
	vm, err := r.currentVM(ctx, env)
	if err != nil {
		return nil, nil, err
	}
	vmi, err := r.currentVMI(ctx, env)
	if err != nil {
		return nil, nil, err
	}
	return vm, vmi, nil
}

// reconcilePlatformAndStorage checks the platform the environment needs and
// converges its disks, reporting the disks on their condition and returning both
// verdicts. PlatformReady is the caller's to write: the address step reports on
// it too, and it takes one verdict for the pass.
// handled is set when the pass must stop with result before any workload is
// rendered: an unusable platform, or a disk that failed.
func (r *VMEnvironmentReconciler) reconcilePlatformAndStorage(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	image *aiv1alpha1.VMImage, dv *unstructured.Unstructured, disks []vmDataDiskAttachment, cfg VMEnvironmentControllerConfig,
	guestRunning bool,
) (vmPlatformState, vmStorageState, []vmDataDiskAttachment, ctrl.Result, bool) {
	platform := r.vmPlatformCheck(ctx, cfg)

	// The disks are converged before any workload is rendered: their claims are
	// the VM's volumes, and the clone's progress is what the user watches while
	// the environment is still Pending. With no usable platform there is
	// nothing to clone onto, and the storage condition carries the platform's
	// own reason rather than a failure of its own.
	storage := vmStorageState{phase: platform.reason, message: platform.message}
	if platform.ready {
		system := r.reconcileSystemDisk(ctx, env, desired, image, dv, cfg, guestRunning)
		storage = vmStorageState(system)
		// A data disk whose claim the spec only references is reported but never
		// created; an owned one is created and grown here. A failure is carried
		// into storage rather than returned: the disk branch below reports it on
		// the conditions and the phase, and requeues the pass.
		disksState, resolved, err := r.reconcileDataDisks(ctx, env, desired, disks, cfg, guestRunning)
		switch {
		case errors.Is(err, errVMDataDiskRace):
			// The claim appeared or was replaced after this pass resolved the
			// disks, so the spec gate above saw a different object and never
			// checked its volume mode, access modes or retention record. Nothing
			// is adopted, grown or rendered on this pass's guess: the retry
			// resolves the stored claim and runs the gate over it. A stop still
			// proceeds, since it needs no storage.
			storage = disksState
			if env.Spec.Running {
				setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionStorageReady, false, reasonDiskNotBound, err.Error())
				setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, false, "StorageNotReady", "No route can be published")
				setVMPhase(&desired.Status, aiv1alpha1.VMPhasePending, reasonDiskNotBound, err.Error())
				desired.Status.Endpoints = nil
				setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhasePending)
				return platform, storage, disks, ctrl.Result{RequeueAfter: vmPollInterval}, true
			}
		case err != nil:
			storage = disksState
		default:
			disks = resolved
			storage = worseVMStorageState(storage, disksState)
		}
	}
	if storage.ready {
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionStorageReady, true, diskPhaseReady, "The environment's disks are ready")
	} else {
		// The condition speaks the design's reason vocabulary, which is not the
		// disk's own phase token: a failed clone is ImportFailed here and Failed
		// in status.systemDisk, and an unbound claim is DiskNotBound.
		reason := storage.phase
		switch storage.phase {
		case diskPhaseFailed:
			reason = reasonImportFailed
		case diskPhasePending:
			reason = reasonDiskNotBound
		}
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionStorageReady, false, reason, storage.message)
	}

	if !platform.ready {
		phase := aiv1alpha1.VMPhasePending
		if platform.fatal {
			phase = aiv1alpha1.VMPhaseFailed
		}
		setVMPhase(&desired.Status, phase, platform.reason, platform.message)
		desired.Status.Endpoints = nil
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, false, reasonPlatformNotReady, "No route can be published")
		setVMReadyCondition(&desired.Status, phase)
		return platform, storage, disks, ctrl.Result{RequeueAfter: vmPollInterval}, true
	}

	// A disk whose clone failed is not a workload to start: nothing below is
	// rendered until the disk is re-created (the spec change that does so is the
	// user's). A stop still proceeds, though: taking a guest down needs no
	// storage, and leaving it up would keep a disk failure from being acted on.
	if storage.phase == diskPhaseFailed {
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, false, "StorageNotReady", "No route can be published")
		if env.Spec.Running {
			setVMPhase(&desired.Status, aiv1alpha1.VMPhaseFailed, "ImportFailed", storage.message)
			desired.Status.Endpoints = nil
			setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseFailed)
			return platform, storage, disks, ctrl.Result{RequeueAfter: vmPollInterval}, true
		}
	}
	// A claim the spec references that does not exist yet has no resolved volume
	// mode: rendering it with the Filesystem guess would record a device shape
	// the claim may contradict when it appears. Wait for it, and keep a stop
	// allowed for the same reason as above.
	if missing := missingExternalVMDataDisk(disks); missing != "" && env.Spec.Running {
		message := fmt.Sprintf("PersistentVolumeClaim %s/%s does not exist", env.Namespace, missing)
		setVMPhase(&desired.Status, aiv1alpha1.VMPhasePending, reasonDiskNotBound, message)
		desired.Status.Endpoints = nil
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, false, "StorageNotReady", "No route can be published")
		setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhasePending)
		return platform, storage, disks, ctrl.Result{RequeueAfter: vmPollInterval}, true
	}
	return platform, storage, disks, ctrl.Result{}, false
}

// reconcilePlatformStorageAndNetwork converges what the environment needs
// before anything is rendered, in the order the design gives them: the platform
// and its disks (§4.2 steps 3 and 4), then the layer-2 address (step 5), which
// has to be there before the VirtualMachine naming its network is created.
// handled reports that the pass stops here with result, and err is non-nil only
// then, when a step could not be run at all. Converging the three in one
// function keeps the pass with a single decision point before the render.
//
// The address gate reads the pass's own decision to have the guest run, made
// here because it is made on the disks the step above resolved: the stop half of
// a restart asks for a halted guest while the spec still says running, and a
// record lost under an instance that survived is recovered by a stop
// (::vmUnrecordedDiskChange). A pass that is asking for a running guest keeps
// returning at the gate, so a start stays blocked until the address is usable.
// The lifecycle block below makes the same decision again at the write, for the
// render, where its stop clock is stamped (::reconcile).
func (r *VMEnvironmentReconciler) reconcilePlatformStorageAndNetwork(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	image *aiv1alpha1.VMImage, dv *unstructured.Unstructured, disks []vmDataDiskAttachment, cfg VMEnvironmentControllerConfig,
	vm, vmi *unstructured.Unstructured, now time.Time,
) (vmPlatformState, vmStorageState, []vmDataDiskAttachment, vmRoCEState, []corev1.Node, ctrl.Result, bool, error) {
	platform, storage, disks, result, handled := r.reconcilePlatformAndStorage(ctx, env, desired, image, dv, disks, cfg, vmi != nil)
	if handled {
		// Nothing below is converged, so the platform's own verdict is the one
		// this pass reports.
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionPlatformReady, platform.ready, platform.reason, platform.message)
		return platform, storage, disks, vmRoCEState{}, nil, result, true, nil
	}
	nodes, err := r.vmListNodes(ctx)
	if err != nil {
		if vmEffectiveRunning(env, vm, vmi, disks, now) {
			return platform, storage, disks, vmRoCEState{}, nil, ctrl.Result{}, true, err
		}
		// A stop must not wait on the node read: withdraw the guest and enforce
		// its stop deadline, then return the error so nothing is applied from a
		// pass that could not evaluate the CPU verdict.
		if stopErr := r.withdrawVMForStop(ctx, env, desired, vm, vmi, disks, cfg, now); stopErr != nil {
			return platform, storage, disks, vmRoCEState{}, nil, ctrl.Result{}, true, stopErr
		}
		return platform, storage, disks, vmRoCEState{}, nil, ctrl.Result{}, true, err
	}
	roce, result, handled, err := r.reconcileVMNetworkGate(ctx, env, desired, platform, disks, vm, vmi, cfg, now)
	return platform, storage, disks, roce, nodes, result, handled, err
}

// reconcileVMNetworkGate converges the guest's network attachments after the
// platform is ready, composes their verdict into the single PlatformReady
// write, and holds back a start until every requested attachment is ready. A
// stop is never gated on an attachment: taking a guest down needs no address,
// so the pass keeps moving while the guest is meant to be halted.
// The lifecycle decision is made here because it is made on the disks the
// platform step resolved: the stop half of a restart asks for a halted guest
// while the spec still says running, and a record lost under an instance that
// survived is recovered by a stop (::vmUnrecordedDiskChange).
func (r *VMEnvironmentReconciler) reconcileVMNetworkGate(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	platform vmPlatformState, disks []vmDataDiskAttachment,
	vm, vmi *unstructured.Unstructured, cfg VMEnvironmentControllerConfig, now time.Time,
) (vmRoCEState, ctrl.Result, bool, error) {
	startWanted, _, stopRequested := vmRunningDecision(env, vm, vmi, now)
	// The recovery stop folds into the decision here: it is a stop this pass asks
	// for, so it is not gated on an attachment either.
	_, startWanted, _ = vmUnrecordedDiskChange(env, vm, vmi, disks, startWanted, stopRequested, now)

	// The underlay converges first: the IPClaim holds the address and mints the
	// NAD that the VirtualMachine's second interface names, and a VM rendered
	// before that NAD exists comes up without it (design §9.2, §9.3).
	underlay, err := r.reconcileUnderlay(ctx, env)
	if err != nil {
		return r.networkStepFailure(desired, platform, vmReasonUnderlayUnavailable, startWanted, err)
	}
	desired.Status.IP = underlay.address
	roce, err := r.reconcileRoCE(ctx, env, vmi)
	if err != nil {
		return r.networkStepFailure(desired, platform, vmReasonRoCEUnavailable, startWanted, err)
	}
	gpu, err := r.reconcileVMGPU(ctx, env, vmi)
	if err != nil {
		return r.networkStepFailure(desired, platform, vmReasonGpuUnavailable, startWanted, err)
	}
	if roce.requested && roce.ready && gpu.requested && gpu.ready {
		problem, err := r.vmGPUAndRoCECommonNodeCheck(ctx, env, cfg, vmi)
		if err != nil {
			return r.networkStepFailure(desired, platform, vmReasonRoCEUnavailable, startWanted, err)
		}
		if problem != "" {
			roce = vmRoCEState{requested: true, reason: vmReasonRoCEUnavailable, message: problem}
		}
	}

	// PlatformReady carries one composed verdict, and is written once: the
	// platform the environment needs is the platform the cluster serves, or the
	// attachments it asks for. Writing the platform's verdict and then replacing
	// it with the network's renews LastTransitionTime twice within the pass
	// whenever the two disagree — meta.SetStatusCondition renews it on every
	// status change — and the pass then stores a status whose only difference
	// from the stored one is a timestamp: a status write, which through this
	// controller's own watch is another pass.
	ready, reason, message := vmNetworkVerdict(platform, underlay, roce, gpu)
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionPlatformReady, ready, reason, message)

	attachmentFailed := (underlay.requested && !underlay.ready) ||
		(roce.requested && !roce.ready) || (gpu.requested && !gpu.ready)
	if attachmentFailed && startWanted {
		// The platform's resources for this environment are not in place, so
		// nothing below is rendered — an existing VM is left as it is, and a VM
		// that is running keeps the address it already holds: a claim that broke
		// after binding keeps its address (§10.4). The phase stays Pending, never
		// Failed (§12.2).
		setVMPhase(&desired.Status, aiv1alpha1.VMPhasePending, reason, message)
		desired.Status.Endpoints = nil
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, false, reasonPlatformNotReady, "No route can be published")
		setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhasePending)
		return roce, ctrl.Result{RequeueAfter: vmPollInterval}, true, nil
	}
	// L4 application listeners are claimed before the VM is written, so the
	// pool capacity the spec gate checked cannot be taken by another
	// environment between preflight and route publication. A live guest that is
	// not starting or restarting skips this pre-start gate: ordinary route
	// publication reports a failed listener on RouteReady while the running
	// guest keeps its working endpoints.
	if startWanted && vmHasAppL4Ports(env) && vmIssuesStart(vm) {
		result, handled, err := r.gateVMAppL4Ports(ctx, env, desired, vm, vmi, disks, cfg, now)
		if handled || err != nil {
			return roce, result, true, err
		}
	}
	return roce, ctrl.Result{}, false, nil
}

// vmIssuesStart reports whether this pass is a real start or restart of the
// VM, as opposed to a live guest whose VM record already says running.
func vmIssuesStart(vm *unstructured.Unstructured) bool {
	return vm == nil || !vmStoredRunning(vm)
}

// gateVMAppL4Ports reserves the application L4 listeners before the VM is
// written. A refused port becomes a finding; a Gateway that is unavailable
// keeps the environment Pending and requeues without writing the VM as
// running, so two starts cannot race for a port no ListenerSet claims; any
// other failure is recorded as a step failure.
func (r *VMEnvironmentReconciler) gateVMAppL4Ports(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	vm, vmi *unstructured.Unstructured, disks []vmDataDiskAttachment, cfg VMEnvironmentControllerConfig, now time.Time,
) (ctrl.Result, bool, error) {
	if vmi == nil {
		// The instance is gone: whatever stop was in flight has finished, even
		// though this gate returns before reconcileStop would clear the flag.
		desired.Status.Stopping = false
	}
	portFindings, unavailable, err := r.reserveVML4Ports(ctx, env, cfg)
	if err != nil {
		result, err := r.recordVMStepFailure(desired, err)
		return result, true, err
	}
	if unavailable.message != "" {
		setVMPhase(&desired.Status, aiv1alpha1.VMPhasePending, unavailable.reason, unavailable.message)
		desired.Status.Endpoints = nil
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, false, unavailable.reason, unavailable.message)
		setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhasePending)
		return ctrl.Result{RequeueAfter: vmPollInterval}, true, nil
	}
	if len(portFindings) > 0 {
		if err := r.refuseVMFindings(ctx, env, desired, vm, vmi, disks, portFindings, cfg, now); err != nil {
			return ctrl.Result{}, true, err
		}
		return ctrl.Result{RequeueAfter: vmPollInterval}, true, nil
	}
	return ctrl.Result{}, false, nil
}

// networkStepFailure records a network step that could not be run at all. A
// start is stopped with the failure recorded as a step failure; a stop keeps
// going with the failure as the pass's network verdict, because taking a guest
// down needs no address and an in-flight stop must reach its deadline.
func (r *VMEnvironmentReconciler) networkStepFailure(desired *aiv1alpha1.VMEnvironment, platform vmPlatformState,
	reason string, startWanted bool, err error,
) (vmRoCEState, ctrl.Result, bool, error) {
	if startWanted {
		setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionPlatformReady, platform.ready, platform.reason, platform.message)
		stepResult, stepErr := r.recordVMStepFailure(desired, err)
		return vmRoCEState{requested: true}, stepResult, true, stepErr
	}
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionPlatformReady, false, reason, err.Error())
	return vmRoCEState{requested: true}, ctrl.Result{}, false, nil
}

// vmNetworkVerdict composes the platform's verdict with the requested
// attachments' into the one PlatformReady verdict the pass writes.
func vmNetworkVerdict(platform vmPlatformState, underlay vmUnderlayState, roce vmRoCEState, gpu vmGPUState) (bool, string, string) {
	ready, reason, message := platform.ready, platform.reason, platform.message
	if underlay.requested {
		ready, reason, message = underlay.ready, underlay.reason, underlay.message
	}
	if roce.requested {
		if !underlay.requested {
			ready, reason, message = roce.ready, roce.reason, roce.message
		} else if underlay.ready && (!roce.ready || message == platform.message) {
			// The underlay is ready and RoCE was requested too: a RoCE failure
			// is the composed verdict, and with both ready the underlay's gateway
			// sentence is the more informative one unless it is the generic ready
			// sentence, in which case the RoCE sentence (address, pool, duplicate
			// finding) is.
			ready, reason, message = roce.ready, roce.reason, roce.message
		}
	}
	if gpu.requested {
		switch {
		case !ready:
		case !gpu.ready, message == platform.message:
			ready, reason, message = gpu.ready, gpu.reason, gpu.message
		}
	}
	return ready, reason, message
}

// reconcileStop drives a stop to completion. A guest still up past the
// configured grace is force-stopped — ACPI shutdown is a request the guest may
// ignore — and a completed stop is recorded once per request. running is the
// effective decision for this pass, which is false during the stop half of a
// restart even though the spec asks for a running guest. It returns the VMI as
// it stands afterwards, and whether this pass recorded a stop whose markers a
// later pass still has to clear.
func (r *VMEnvironmentReconciler) reconcileStop(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	vm, vmi *unstructured.Unstructured, running bool, stopRequested string, cfg VMEnvironmentControllerConfig, now time.Time,
) (*unstructured.Unstructured, bool, error) {
	stopping := !running && vmi != nil
	intent := vmForceStopRequested(vm, stopRequested)
	forced := vmForceStopAccepted(vm, stopRequested)
	outcome := ""
	desired.Status.Stopping = stopping
	if stopping && stopRequested != "" {
		force, err := r.forceStopExpired(ctx, vm, vmi, stopRequested, cfg, now)
		if err != nil {
			return vmi, false, err
		}
		vm = force.vm
		if force.gone {
			outcome = force.outcome
			desired.Status.Stopping = false
			vmi = nil
		}
	}

	// A completed stop is recorded once per request.
	if !env.Spec.Running && vmi == nil && stopRequested != "" {
		recorded, err := r.completeStop(ctx, env, desired, vm, stopRequested, outcome, forced, intent, cfg)
		return vmi, recorded, err
	}

	// The stop half of a restart ends in the pass that already asks for the
	// guest to start again, so the block above never sees it.
	if running && vmi == nil {
		recorded, err := r.reportRestartKill(ctx, env, vm, cfg)
		if err != nil {
			return vmi, false, err
		}
		if recorded {
			return vmi, true, nil // the next pass clears the markers
		}
	}

	// A stop that is no longer in flight has nothing left marked; this also
	// clears what the stop half of a restart left behind.
	if !stopping {
		if err := r.clearVMAnnotations(ctx, vm,
			vmForceStopRequestedAnnotation, vmForceStopAcceptedAnnotation,
			vmStopCompletedAnnotation, vmStopCompletedOutcomeAnnotation,
			vmStopCompletedForAnnotation); err != nil {
			return vmi, false, err
		}
	}
	return vmi, false, nil
}

// forceStopState is what one pass learned issuing a force delete.
type forceStopState struct {
	vm      *unstructured.Unstructured
	outcome string // a vmStopOutcome*, set only once the instance is gone
	gone    bool
}

// forceStopExpired issues this stop's force delete once the grace is over. The
// intent is recorded before the delete is issued: the delete is irreversible,
// and a record written afterwards can be lost to a failed write while the
// instance disappears. Intent is not evidence of a kill, though — a rejected
// or failed delete leaves only that marker — so acceptance is recorded
// separately, once the API server has taken the delete.
func (r *VMEnvironmentReconciler) forceStopExpired(ctx context.Context, vm, vmi *unstructured.Unstructured,
	stopRequested string, cfg VMEnvironmentControllerConfig, now time.Time,
) (forceStopState, error) {
	state := forceStopState{vm: vm}
	requested, err := time.Parse(time.RFC3339, stopRequested)
	if err != nil || now.Sub(requested) <= cfg.StopGrace {
		return state, nil
	}
	forced := vmForceStopAccepted(vm, stopRequested)
	wroteIntent := !vmForceStopRequested(vm, stopRequested)
	if wroteIntent {
		updated, err := r.markVMForceStop(ctx, vm, stopRequested)
		if err != nil {
			return state, err
		}
		vm = updated
	}
	deleted, err := r.forceStopVMI(ctx, vmi)
	if err != nil {
		// The delete may have been accepted before the error. The intent
		// stays, but no acceptance is claimed: a later pass that finds the
		// instance gone records the outcome as unconfirmed, not as a kill,
		// and raises no Warning.
		return state, err
	}
	state.vm = vm
	switch {
	case deleted:
		if !forced {
			updated, err := r.markVMForceStopAccepted(ctx, vm, stopRequested)
			if err != nil {
				return state, err
			}
			if updated != nil {
				state.vm = updated
			}
		}
	case forced:
		// An earlier pass's delete was accepted and has now taken effect: the
		// guest was killed, not shut down.
		state.outcome = vmStopOutcomeForced
		state.gone = true
	default:
		// The delete found nothing. That is the user's own stop only when this
		// pass wrote the intent, so no earlier delete can have been accepted.
		// Otherwise an earlier pass's delete may have been accepted before it
		// failed, and the outcome is unknown.
		state.gone = true
		if wroteIntent {
			state.outcome = vmStopOutcomeGraceful
		} else {
			state.outcome = vmStopOutcomeUnconfirmed
		}
	}
	// KubeVirt's delete is asynchronous: the VMI can outlive the call while
	// its finalizers run. The stop therefore stays in flight, and a later
	// pass that reads the instance as gone completes it.
	return state, nil
}

// completeStop records a completed stop once per request. Its completion time
// and outcome are persisted on the VM before the status record, so a retry
// after a failed status write records the same result rather than a later one,
// and they are scoped to the request that produced them, so a completion an
// earlier stop left behind is never replayed for a later one.
// The markers are cleared only once the stored status carries that record: a
// pass that clears them first would lose the stop altogether if the status
// write then failed.
func (r *VMEnvironmentReconciler) completeStop(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	vm *unstructured.Unstructured, stopRequested, outcome string, forced, intent bool, cfg VMEnvironmentControllerConfig,
) (bool, error) {
	completedAt, completedOutcome := vmRecordedStop(vm, stopRequested)
	if completedAt.IsZero() {
		// Taken now, after the instance was observed gone, rather than at the
		// pass's start, which a long pass can put before the request itself.
		// The request bounds the instant from below.
		completedAt = time.Now().UTC().Truncate(time.Second)
		if requested, err := time.Parse(time.RFC3339, stopRequested); err == nil && completedAt.Before(requested) {
			completedAt = requested
		}
		switch {
		case outcome != "":
			completedOutcome = outcome
		case forced:
			completedOutcome = vmStopOutcomeForced
		case intent:
			// A force was attempted and no acceptance was ever recorded: the
			// guest may have been killed, but no pass can prove it.
			completedOutcome = vmStopOutcomeUnconfirmed
		default:
			completedOutcome = vmStopOutcomeGraceful
		}
		// The annotation is RFC 3339, which carries whole seconds. Taking the
		// time at that precision keeps the record this pass computes equal to
		// the one a later pass reads back from the stored status.
		if err := r.markVMStopCompleted(ctx, vm, completedAt, completedOutcome, stopRequested); err != nil {
			return false, err
		}
		// The Warning accompanies the recording of a kill, and only then: the
		// persisted outcome above is what makes a retry after a failed status
		// write silent.
		if completedOutcome == vmStopOutcomeForced {
			r.recordVMAutoStop(env, cfg)
		}
	}
	reason, recordedForced := vmStopReason(completedOutcome)
	at := metav1.NewTime(completedAt)
	recorded := desired.Status.LastStop == nil ||
		!desired.Status.LastStop.At.Equal(&at) ||
		desired.Status.LastStop.Forced != recordedForced ||
		desired.Status.LastStop.Reason != reason
	if recorded {
		desired.Status.LastStop = &aiv1alpha1.VMStopRecord{At: at, Forced: recordedForced, Reason: reason}
		return true, nil
	}
	if err := r.clearVMAnnotations(ctx, vm,
		vmStopRequestedAnnotation, vmStopCompletedAnnotation,
		vmStopCompletedOutcomeAnnotation, vmStopCompletedForAnnotation,
		vmForceStopRequestedAnnotation, vmForceStopAcceptedAnnotation); err != nil {
		return false, err
	}
	return false, nil
}

// reportRestartKill raises the Warning for a stop the platform killed during
// the stop half of a restart. The persisted completion — scoped to the request
// whose delete was accepted — makes it one-shot.
func (r *VMEnvironmentReconciler) reportRestartKill(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vm *unstructured.Unstructured, cfg VMEnvironmentControllerConfig,
) (bool, error) {
	if vm == nil {
		return false, nil
	}
	accepted := vm.GetAnnotations()[vmForceStopAcceptedAnnotation]
	if accepted == "" {
		return false, nil
	}
	if at, _ := vmRecordedStop(vm, accepted); !at.IsZero() {
		return false, nil // this kill has already been reported
	}
	completedAt := time.Now().UTC().Truncate(time.Second)
	if requested, err := time.Parse(time.RFC3339, accepted); err == nil && completedAt.Before(requested) {
		completedAt = requested
	}
	if err := r.markVMStopCompleted(ctx, vm, completedAt, vmStopOutcomeForced, accepted); err != nil {
		return false, err
	}
	r.recordVMAutoStop(env, cfg)
	return true, nil
}

// vmForceStopRequested reports whether this stop's force delete was attempted.
// Intent alone is not evidence of a kill; see vmForceStopAccepted.
func vmForceStopRequested(vm *unstructured.Unstructured, stopRequested string) bool {
	if vm == nil || stopRequested == "" {
		return false
	}
	return vm.GetAnnotations()[vmForceStopRequestedAnnotation] == stopRequested
}

// vmForceStopAccepted reports whether the API server accepted this stop's force
// delete. It is what the completed stop's record reads as Forced.
func vmForceStopAccepted(vm *unstructured.Unstructured, stopRequested string) bool {
	if vm == nil || stopRequested == "" {
		return false
	}
	return vm.GetAnnotations()[vmForceStopAcceptedAnnotation] == stopRequested
}

// errVMForceStopUnrecorded refuses a force delete whose record the controller
// cannot write: the VM holding it is gone. The next pass recreates the VM and
// tries again.
var errVMForceStopUnrecorded = errors.New("the VirtualMachine that records the forced stop is gone")

// markVMForceStop records that this stop's force delete is being issued,
// returning the updated object so later writes in the same pass do not build
// on the resource version this one superseded.
func (r *VMEnvironmentReconciler) markVMForceStop(ctx context.Context, vm *unstructured.Unstructured, request string) (*unstructured.Unstructured, error) {
	if vm == nil {
		return nil, errVMForceStopUnrecorded
	}
	return r.markVMForceStopState(ctx, vm, vmForceStopRequestedAnnotation, request)
}

// markVMForceStopAccepted records that this stop's force delete was accepted,
// returning nil when the record cannot be attached. The write is retried
// against a freshly read VM: a status update between the delete and this write
// is ordinary, and must not cost the stop its record. The acceptance is
// attached only to the VM this pass wrote the intent to — a replacement has a
// different UID, and a later stop a different request — so neither inherits
// evidence of a kill it did not suffer.
func (r *VMEnvironmentReconciler) markVMForceStopAccepted(ctx context.Context, vm *unstructured.Unstructured, request string) (*unstructured.Unstructured, error) {
	if vm == nil {
		return nil, errVMForceStopUnrecorded
	}
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		// Read through to the API server: the cache can lag the intent write
		// this pass just made, and a stale read would look like a foreign stop.
		reader = r.APIReader
	}
	var accepted *unstructured.Unstructured
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := newVirtualMachineObject()
		if err := reader.Get(ctx, client.ObjectKeyFromObject(vm), latest); err != nil {
			if apierrors.IsNotFound(err) {
				return nil // the record is gone; there is nothing to attach the evidence to
			}
			return err
		}
		if latest.GetUID() != vm.GetUID() || latest.GetAnnotations()[vmForceStopRequestedAnnotation] != request {
			return nil // another VM, or another stop: leave its record alone
		}
		updated, err := r.markVMForceStopState(ctx, latest, vmForceStopAcceptedAnnotation, request)
		if err != nil {
			return err
		}
		accepted = updated
		return nil
	})
	return accepted, err
}

func (r *VMEnvironmentReconciler) markVMForceStopState(ctx context.Context, vm *unstructured.Unstructured, key, request string) (*unstructured.Unstructured, error) {
	updated := vm.DeepCopy()
	annotations := updated.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[key] = request
	updated.SetAnnotations(annotations)
	if err := r.Update(ctx, updated); err != nil {
		return vm, err
	}
	return updated, nil
}

// vmRecordedStop is the completion persisted for this stop request, zero when
// none is: a completion an earlier stop left on the VM is not replayed for a
// later one.
func vmRecordedStop(vm *unstructured.Unstructured, request string) (time.Time, string) {
	if vm == nil || request == "" {
		return time.Time{}, ""
	}
	annotations := vm.GetAnnotations()
	if annotations[vmStopCompletedForAnnotation] != request {
		return time.Time{}, ""
	}
	at, err := time.Parse(time.RFC3339, annotations[vmStopCompletedAnnotation])
	if err != nil {
		return time.Time{}, ""
	}
	return at, annotations[vmStopCompletedOutcomeAnnotation]
}

// vmStopReason maps a persisted outcome to the fields of the status record.
func vmStopReason(outcome string) (reason string, forced bool) {
	switch outcome {
	case vmStopOutcomeForced:
		return "Forced", true
	case vmStopOutcomeUnconfirmed:
		return "ForceUnconfirmed", false
	default:
		return "UserRequested", false
	}
}

// markVMStopCompleted persists the stop's completion time and outcome on the
// VM, scoped to the request that produced them.
func (r *VMEnvironmentReconciler) markVMStopCompleted(ctx context.Context, vm *unstructured.Unstructured, at time.Time, outcome, request string) error {
	if vm == nil {
		return nil
	}
	updated := vm.DeepCopy()
	annotations := updated.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[vmStopCompletedAnnotation] = at.UTC().Format(time.RFC3339)
	annotations[vmStopCompletedOutcomeAnnotation] = outcome
	annotations[vmStopCompletedForAnnotation] = request
	updated.SetAnnotations(annotations)
	return r.Update(ctx, updated)
}

// recordVMAutoStop raises the Warning for a guest the platform had to kill.
func (r *VMEnvironmentReconciler) recordVMAutoStop(env *aiv1alpha1.VMEnvironment, cfg VMEnvironmentControllerConfig) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, reasonForceStopped, reasonForceStopped,
		"Guest %s/%s did not stop within %s; the instance was killed", env.Namespace, env.Name, cfg.StopGrace)
}

// recordVMStepFailure records a step's error on the status before returning it,
// so the error reaches backoff while its cause is visible on the object. The
// phase leaves Running, and an endpoint is a promise that something answers:
// the published addresses and the route verdict are withdrawn too, so a later
// successful pass publishes fresh ones instead of a stale surface.
func (r *VMEnvironmentReconciler) recordVMStepFailure(desired *aiv1alpha1.VMEnvironment, err error) (ctrl.Result, error) {
	setVMPhase(&desired.Status, aiv1alpha1.VMPhaseFailed, reasonReconcileFailed, err.Error())
	setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseFailed)
	desired.Status.Endpoints = nil
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, false, reasonReconcileFailed, err.Error())
	// The status write is in Reconcile; this pass returns the error so the
	// manager retries with backoff.
	return ctrl.Result{}, err
}

// recordVMCreated announces the VirtualMachine's creation, which happens once
// per environment: the object is owned by it and is never recreated while it
// exists.
func (r *VMEnvironmentReconciler) recordVMCreated(env *aiv1alpha1.VMEnvironment) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(env, nil, corev1.EventTypeNormal, eventReasonCreated, eventReasonCreated,
		"VMEnvironment %s/%s created VirtualMachine %s", env.Namespace, env.Name, env.Name)
}

// recordVMRestarted announces the start half of a restart. It is raised where
// the processed mark is written, so a retried pass cannot repeat it.
func (r *VMEnvironmentReconciler) recordVMRestarted(env *aiv1alpha1.VMEnvironment) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(env, nil, corev1.EventTypeNormal, reasonRestarted, reasonRestarted,
		"VMEnvironment %s/%s restarted its guest", env.Namespace, env.Name)
}

// vmWasProvisioned reports whether a Stopped event this pass announces has a
// guest behind it. The stored phase alone cannot tell a spec the controller
// refused before rendering anything (Failed/ImageNotAllowed with no VM) apart
// from a guest that ran and later failed, so a VM record this environment owns
// is the lifecycle evidence. A stored Running phase is evidence on its own.
//
// A failed lookup is returned, not read as "no guest": the caller must not
// persist the Stopped phase until the answer is known, since the event it
// gates can never be emitted once Stopped is the stored phase.
func (r *VMEnvironmentReconciler) vmWasProvisioned(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment) (bool, error) {
	if desired.Status.Phase == nil || desired.Status.Phase.Name != aiv1alpha1.VMPhaseStopped ||
		env.Status.Phase == nil || env.Status.Phase.Name == "" ||
		env.Status.Phase.Name == aiv1alpha1.VMPhaseStopped {
		return false, nil
	}
	if env.Status.Phase.Name == aiv1alpha1.VMPhaseRunning {
		return true, nil
	}
	vm, err := r.currentVM(ctx, env)
	if err != nil {
		return false, err
	}
	return vm != nil && vmOwnedBy(vm, env), nil
}

// emitVMTransition records the events §12.1 names for the transitions this
// story owns. The previous phase is the stored one, so a pass that observes the
// same state again is silent. None of these fire on a first sighting of the
// state the object was created in — except GuestReady, which is a transition
// from "not read yet" into ready and is worth announcing. provisioned says
// whether a Stopped event has a guest behind it (see vmWasProvisioned).
func (r *VMEnvironmentReconciler) emitVMTransition(env, desired *aiv1alpha1.VMEnvironment, provisioned bool) {
	if r.Recorder == nil {
		return
	}
	r.emitVMMigrationTransition(env, desired)
	if desired.Status.Phase == nil {
		return
	}
	oldPhase, oldReason := aiv1alpha1.VMPhaseName(""), ""
	if env.Status.Phase != nil {
		oldPhase, oldReason = env.Status.Phase.Name, env.Status.Phase.Reason
	}
	phase, reason := desired.Status.Phase.Name, desired.Status.Phase.Reason
	switch {
	case phase == aiv1alpha1.VMPhaseRunning && oldPhase != aiv1alpha1.VMPhaseRunning:
		r.Recorder.Eventf(env, nil, corev1.EventTypeNormal, eventReasonStarted, eventReasonStarted,
			"VMEnvironment %s/%s is running", env.Namespace, env.Name)
	case phase == aiv1alpha1.VMPhaseStopped && oldPhase != "" && oldPhase != aiv1alpha1.VMPhaseStopped &&
		(oldPhase == aiv1alpha1.VMPhaseRunning || provisioned):
		// Only a provisioned guest can have been stopped: the stored phase may be
		// Failed for a spec the controller refused, in which case no VM ever
		// existed and there is no stop to announce.
		r.Recorder.Eventf(env, nil, corev1.EventTypeNormal, eventReasonStopped, eventReasonStopped,
			"VMEnvironment %s/%s is stopped", env.Namespace, env.Name)
	case phase == aiv1alpha1.VMPhaseFailed && reason == reasonGuestBootTimeout &&
		(oldPhase != phase || oldReason != reason):
		// The boot deadline is evaluated on every pass; only the pass that
		// crosses it is news.
		r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, reasonGuestBootTimeout, reasonGuestBootTimeout,
			"VMEnvironment %s/%s: %s", env.Namespace, env.Name, desired.Status.Phase.Message)
	}
	r.emitVMConditionTransitions(env, desired)
}

// emitVMMigrationTransition records the events §12.1 names for a migration
// reaching a terminal or refused state. The previous stored state makes a pass
// that observes the same record again silent.
func (r *VMEnvironmentReconciler) emitVMMigrationTransition(env, desired *aiv1alpha1.VMEnvironment) {
	now := desired.Status.Migration
	old := env.Status.Migration
	if now == nil {
		return
	}
	if old != nil && old.State == now.State && old.Request == now.Request {
		if now.State != vmMigrationStateRejected || (old.Reason == now.Reason && old.Message == now.Message) {
			return
		}
	}
	switch now.State {
	case vmMigrationStateSucceeded:
		r.Recorder.Eventf(env, nil, corev1.EventTypeNormal, reasonMigrated, reasonMigrated,
			"VMEnvironment %s/%s: %s", env.Namespace, env.Name, nonEmpty(now.Message, vmMigrationSucceededFallback))
	case vmMigrationStateFailed:
		r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, reasonMigrationFailed, reasonMigrationFailed,
			"VMEnvironment %s/%s: %s", env.Namespace, env.Name, nonEmpty(now.Message, vmMigrationFailedFallback))
	case vmMigrationStateRejected:
		r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, reasonMigrationRejected, reasonMigrationRejected,
			"VMEnvironment %s/%s: migration rejected (%s): %s", env.Namespace, env.Name,
			nonEmpty(now.Reason, reasonMigrationRejected), nonEmpty(now.Message, vmMigrationRejectedFallback))
	}
}

// emitVMConditionTransitions announces the state changes of the two conditions
// whose transitions §12.1 names events for: the disk becoming usable, and the
// guest finishing boot. Each fires on the pass that crosses the boundary.
func (r *VMEnvironmentReconciler) emitVMConditionTransitions(env, desired *aiv1alpha1.VMEnvironment) {
	storageNow := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionStorageReady)
	storageBefore := meta.FindStatusCondition(env.Status.Conditions, aiv1alpha1.ConditionStorageReady)
	if storageNow != nil && storageNow.Status == metav1.ConditionTrue &&
		(storageBefore == nil || storageBefore.Status != metav1.ConditionTrue) {
		r.Recorder.Eventf(env, nil, corev1.EventTypeNormal, reasonImported, reasonImported,
			"VMEnvironment %s/%s: the system disk is ready", env.Namespace, env.Name)
	}
	if storageNow != nil && storageNow.Status == metav1.ConditionFalse && storageNow.Reason == reasonImportFailed &&
		(storageBefore == nil || storageBefore.Reason != reasonImportFailed) {
		r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, reasonImportFailed, reasonImportFailed,
			"VMEnvironment %s/%s: %s", env.Namespace, env.Name, storageNow.Message)
	}
	guestNow := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionGuestReady)
	guestBefore := meta.FindStatusCondition(env.Status.Conditions, aiv1alpha1.ConditionGuestReady)
	if guestNow != nil && guestNow.Status == metav1.ConditionTrue &&
		(guestBefore == nil || guestBefore.Status != metav1.ConditionTrue) {
		r.Recorder.Eventf(env, nil, corev1.EventTypeNormal, reasonGuestReady, reasonGuestReady,
			"VMEnvironment %s/%s: the guest is ready", env.Namespace, env.Name)
	}
	routeNow := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionRouteReady)
	routeBefore := meta.FindStatusCondition(env.Status.Conditions, aiv1alpha1.ConditionRouteReady)
	if routeNow != nil && routeNow.Status == metav1.ConditionFalse && routeNow.Reason == reasonConsoleProxyUnavailable &&
		(routeBefore == nil || routeBefore.Reason != reasonConsoleProxyUnavailable) {
		r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, reasonConsoleProxyUnavailable, reasonConsoleProxyUnavailable,
			"VMEnvironment %s/%s: %s", env.Namespace, env.Name, routeNow.Message)
	}
}

// vmLauncherFaultState reads the instance's virt-launcher pod and classifies
// its container state.
func (r *VMEnvironmentReconciler) vmLauncherFaultState(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vmi *unstructured.Unstructured,
) (*vmLauncherFault, error) {
	if !env.Spec.Running || vmi == nil {
		// A stopped environment's launcher is not this story's to explain.
		return nil, nil
	}
	pods, err := r.vmLauncherPods(ctx, env, vmi)
	if err != nil {
		return nil, err
	}
	return launcherFault(pods), nil
}

// vmLauncherPods finds the virt-launcher pods KubeVirt created for the
// instance. Each pod carries the virt-launcher label and a controller
// reference to the VMI; the reference identifies it exactly. A pod without one
// is not this instance's, and is ignored here as it is by the watch that maps
// a launcher back to its environment. More than one can match while a live
// migration runs, so the caller decides among them.
func (r *VMEnvironmentReconciler) vmLauncherPods(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vmi *unstructured.Unstructured,
) ([]*corev1.Pod, error) {
	if vmi == nil {
		return nil, nil
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(env.Namespace),
		client.MatchingLabels{virtLauncherLabel: virtLauncherLabelValue}); err != nil {
		return nil, err
	}
	var owned []*corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		if owner := metav1.GetControllerOf(pod); owner != nil && vmi.GetUID() != "" && owner.UID == vmi.GetUID() {
			owned = append(owned, pod)
		}
	}
	return owned, nil
}

// vmSSHChannelState probes the guest's SSH channel once the instance runs and
// the spec asks for one. A failure is an observation, not an error: the guest
// is up and its sshd is not, which is what the caller reports.
func (r *VMEnvironmentReconciler) vmSSHChannelState(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vmi *unstructured.Unstructured,
) vmSSHProbeState {
	if vmi == nil || !env.Spec.Running || vmiPhase(vmi) != vmiPhaseRunning || !vmSSHEnabled(env) {
		return vmSSHProbeState{}
	}
	probe := r.SSHProbe
	if probe == nil {
		probe = dialVMSSH
	}
	address := fmt.Sprintf("%s.%s.svc:%d", vmSSHServiceName(env), env.Namespace, vmSSHPort)
	if err := probe(ctx, address); err != nil {
		return vmSSHProbeState{probed: true,
			message: fmt.Sprintf("The guest's SSH service is not accepting connections at %s", address)}
	}
	return vmSSHProbeState{probed: true, reachable: true}
}

// dialVMSSH opens a TCP connection to the guest's sshd. A successful connect
// is all that is needed: the banner is sshd's business.
func dialVMSSH(ctx context.Context, address string) error {
	conn, err := (&net.Dialer{Timeout: vmSSHProbeTimeout}).DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	return conn.Close()
}

// vmImage reads the image the spec names. A missing entry is reported by the
// spec gate, not as a reconcile error: it is the user's to correct.
func (r *VMEnvironmentReconciler) vmImage(ctx context.Context, env *aiv1alpha1.VMEnvironment) (*aiv1alpha1.VMImage, error) {
	var image aiv1alpha1.VMImage
	err := r.Get(ctx, types.NamespacedName{Name: env.Spec.Image}, &image)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &image, nil
}

// currentVM reads the VirtualMachine derived for the environment, nil when it
// does not exist or the cluster does not serve the kind.
func (r *VMEnvironmentReconciler) currentVM(ctx context.Context, env *aiv1alpha1.VMEnvironment) (*unstructured.Unstructured, error) {
	return r.currentUnstructured(ctx, env, virtualMachineGVK, env.Name)
}

// currentVMI reads the VMI KubeVirt creates, nil when there is none.
func (r *VMEnvironmentReconciler) currentVMI(ctx context.Context, env *aiv1alpha1.VMEnvironment) (*unstructured.Unstructured, error) {
	return r.currentUnstructured(ctx, env, virtualMachineInstanceGVK, env.Name)
}

// currentSystemDisk reads the DataVolume backing the system disk, nil when it
// does not exist.
func (r *VMEnvironmentReconciler) currentSystemDisk(ctx context.Context, env *aiv1alpha1.VMEnvironment) (*unstructured.Unstructured, error) {
	return r.currentUnstructured(ctx, env, dataVolumeGVK, vmRootDiskName(env))
}

func (r *VMEnvironmentReconciler) currentUnstructured(ctx context.Context, env *aiv1alpha1.VMEnvironment, gvk schema.GroupVersionKind, name string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	err := r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, obj)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return obj, nil
}

// vmNameConflict is the derived object that already carries an environment's
// name and is controlled by something else.
type vmNameConflict struct {
	kind    string
	name    string
	message string
}

// vmNameProbe is one derived object checked for a same-name collision.
type vmNameProbe struct {
	kind   string
	name   string
	newObj func() client.Object
	// retained marks a disk the spec keeps out of the environment's garbage
	// collection, so it carries no owner reference.
	retained bool
	// role is the disk role a retained probe accepts; the system disk also
	// accepts a pre-label disk (::vmRetainedDiskProbe).
	role string
	// fresh reads the object through the API reader rather than the cache. A
	// data-disk claim is set here because the pass may adopt it: the cache can
	// lag behind a claim that has just appeared, and adopting one this pass
	// never checked would hand a foreign claim to the garbage collector.
	fresh bool
}

// checkNameConflicts refuses to adopt a same-name object that something else
// controls. The conflict is not retryable, so it is reported as a finding
// rather than an error. dv is the system disk's DataVolume as this pass read
// it; the claim's provenance is checked against it.
func (r *VMEnvironmentReconciler) checkNameConflicts(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	dv *unstructured.Unstructured,
) error {
	// An instance is created by the VirtualMachine, not by the environment, so
	// its owner is checked against the VM rather than the environment. One the
	// VM did not start belongs to another workload, and a stop must never
	// reach it.
	vmi, err := r.currentVMI(ctx, env)
	if err != nil {
		return err
	}
	if vmi != nil && !vmInstanceOwned(vmi) {
		return &vmNameConflictError{conflict: vmNameConflict{
			kind: "VirtualMachineInstance", name: env.Name,
			message: fmt.Sprintf("VirtualMachineInstance %s/%s already exists and is not controlled by this environment",
				env.Namespace, env.Name),
		}}
	}

	probes := []vmNameProbe{
		{kind: "VirtualMachine", name: env.Name, newObj: func() client.Object { return newVirtualMachineObject() }},
		{kind: "DataVolume", name: vmRootDiskName(env), retained: env.Spec.SystemDisk.Retain, role: vmSystemDiskRoleValue,
			newObj: func() client.Object { return newDataVolumeObject() }},
		{kind: secretKind, name: vmCloudInitSecretName(env), newObj: func() client.Object { return &corev1.Secret{} }},
	}
	// A claim the platform creates is checked for a collision too; an external
	// claim is the user's, and attaching whatever lives under that name is the
	// point. A retained data claim must carry both provenance labels before it can
	// be re-used under the same name.
	for _, disk := range env.Spec.DataDisks {
		if disk.Type != aiv1alpha1.VMDataDiskBlock || disk.Size == nil {
			continue
		}
		probes = append(probes, vmNameProbe{kind: persistentVolumeClaimKind, name: vmDataDiskPVCName(env, disk.Name),
			retained: true, role: vmDataDiskRoleValue, fresh: true, newObj: func() client.Object { return &corev1.PersistentVolumeClaim{} }})
	}
	if vmServiceNeeded(env) {
		probes = append(probes, vmNameProbe{kind: "Service", name: vmSSHServiceName(env),
			newObj: func() client.Object { return &corev1.Service{} }})
	}
	if vmL4Exposed(env) {
		probes = append(probes, vmNameProbe{kind: "ListenerSet", name: vmListenerSetName(env),
			newObj: func() client.Object { return &gatewayv1.ListenerSet{} }})
	}
	if vmHasHTTPPorts(env) {
		probes = append(probes, vmNameProbe{kind: httpRouteKind, name: vmHTTPRouteName(env),
			newObj: func() client.Object { return &gatewayv1.HTTPRoute{} }})
	}
	if vmSSHEnabled(env) {
		if env.Spec.SSH == nil || env.Spec.SSH.AuthorizedKeysSecret == nil {
			probes = append(probes, vmNameProbe{kind: secretKind, name: vmSSHClientKeySecretName(env),
				newObj: func() client.Object { return &corev1.Secret{} }})
		}
		if env.Spec.SSH != nil && env.Spec.SSH.PasswordAuth != nil &&
			env.Spec.SSH.PasswordAuth.PasswordSecret == nil {
			probes = append(probes, vmNameProbe{kind: secretKind, name: vmSSHPasswordSecretName(env),
				newObj: func() client.Object { return &corev1.Secret{} }})
		}
	}
	for _, probe := range probes {
		existing := probe.newObj()
		var reader client.Reader = r.Client
		if probe.fresh && r.APIReader != nil {
			reader = r.APIReader
		}
		err := reader.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: probe.name}, existing)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !vmOwnedBy(existing, env) && !vmRetainedDiskProbe(probe, existing, env) {
			return &vmNameConflictError{conflict: vmNameConflict{
				kind: probe.kind, name: probe.name,
				message: fmt.Sprintf("%s %s/%s already exists and is not controlled by this environment",
					probe.kind, env.Namespace, probe.name),
			}}
		}
	}

	// The system disk's claim is created by the clone, so its controller is the
	// DataVolume rather than the environment. It is this environment's only
	// while that DataVolume is there to match: a claim under the derived name
	// with no DataVolume behind it is a leftover of an earlier incarnation or
	// another workload's, and cloning over it would bind or overwrite its data.
	var claim corev1.PersistentVolumeClaim
	err = r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: vmRootDiskName(env)}, &claim)
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
	case err != nil:
		return err
	case !vmRootDiskClaimOwnedBy(&claim, env, dv):
		return &vmNameConflictError{conflict: vmNameConflict{
			kind: persistentVolumeClaimKind, name: vmRootDiskName(env),
			message: fmt.Sprintf("PersistentVolumeClaim %s/%s already exists and is not controlled by this environment",
				env.Namespace, vmRootDiskName(env)),
		}}
	}
	return nil
}

// vmRetainedDiskProbe reports whether a probe found a disk this environment
// created and retained. A retained disk carries no owner reference, which is
// what keeps it out of the environment's collection, so it must also be
// ownerless here: a disk another controller owns is a conflict whatever its
// label says, and adopting it would mount that controller's volume.
//
// A system disk retained before the role label existed carries none; it is
// accepted and relabelled on the next pass (::VMEnvironmentReconciler.adoptVMDiskLabels).
// A data disk must always carry its role label: otherwise the name and
// environment label alone cannot establish that this platform created it.
func vmRetainedDiskProbe(probe vmNameProbe, obj client.Object, env *aiv1alpha1.VMEnvironment) bool {
	if !probe.retained || len(obj.GetOwnerReferences()) != 0 {
		return false
	}
	if obj.GetLabels()[vmEnvironmentLabelKey] != env.Name {
		return false
	}
	role, labelled := obj.GetLabels()[vmDiskRoleLabelKey]
	if probe.role == vmSystemDiskRoleValue {
		return !labelled || role == probe.role
	}
	return labelled && role == probe.role
}

// vmNameConflictError marks the non-retryable same-name conflict.
type vmNameConflictError struct {
	conflict vmNameConflict
}

func (e *vmNameConflictError) Error() string { return e.conflict.message }

// nameConflictOf extracts the conflict from err, if it is one.
func nameConflictOf(err error, conflict *vmNameConflict) bool {
	typed, ok := err.(*vmNameConflictError)
	if !ok {
		return false
	}
	*conflict = typed.conflict
	return true
}

// vmSpecFinding is one spec value the controller refuses to apply.
type vmSpecFinding struct {
	reason  string
	message string
}

// vmSpecFindings reports every spec value the controller will not apply: the
// image must be in the catalogue (and not deprecated for a new environment),
// the disks must meet the image's floor and be the ones already created, a disk
// is only grown while stopped, and the fields later stories own are refused
// rather than silently dropped.
func vmSpecFindings(env *aiv1alpha1.VMEnvironment, image *aiv1alpha1.VMImage, dv *unstructured.Unstructured,
	systemClaim *corev1.PersistentVolumeClaim, vm *unstructured.Unstructured, disks []vmDataDiskAttachment,
) []vmSpecFinding {
	return vmSpecFindingsWithGuest(env, image, dv, systemClaim, vm, disks, nil)
}

func vmSpecFindingsWithGuest(env *aiv1alpha1.VMEnvironment, image *aiv1alpha1.VMImage, dv *unstructured.Unstructured,
	systemClaim *corev1.PersistentVolumeClaim, vm *unstructured.Unstructured, disks []vmDataDiskAttachment,
	vmi *unstructured.Unstructured,
) []vmSpecFinding {
	findings := []vmSpecFinding{}
	if image == nil {
		findings = append(findings, vmSpecFinding{reason: reasonImageNotAllowed,
			message: fmt.Sprintf("VMImage %q is not in the catalogue", env.Spec.Image)})
	} else {
		if image.Spec.Deprecated && dv == nil {
			findings = append(findings, vmSpecFinding{reason: reasonImageNotAllowed, message: imageNotAllowed(image)})
		}
		if env.Spec.SystemDisk.Size.Cmp(image.Spec.MinSystemDisk) < 0 {
			findings = append(findings, vmSpecFinding{reason: "SystemDiskTooSmall",
				message: fmt.Sprintf("spec.systemDisk.size %s is below the image's minimum %s",
					env.Spec.SystemDisk.Size.String(), image.Spec.MinSystemDisk.String())})
		}
	}
	// The volume only grows, and only while the guest is down: a shrink is
	// never possible, and a change under a running guest would ask KubeVirt to
	// resize a volume the guest has open.
	if systemClaim != nil {
		if size, ok := systemClaim.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
			switch {
			case env.Spec.SystemDisk.Size.Cmp(size) < 0:
				findings = append(findings, vmSpecFinding{reason: reasonShrinkNotSupported,
					message: fmt.Sprintf("spec.systemDisk.size %s is below the disk's current size %s; a volume only grows",
						env.Spec.SystemDisk.Size.String(), size.String())})
			case env.Spec.SystemDisk.Size.Cmp(size) > 0 && env.Spec.Running:
				findings = append(findings, vmSpecFinding{reason: reasonStopRequiredForResize,
					message: fmt.Sprintf("spec.systemDisk.size changed from %s to %s while the environment is running; stop it to resize",
						size.String(), env.Spec.SystemDisk.Size.String())})
			}
		}
	}
	for _, disk := range disks {
		// Retention is decided when the platform creates the claim and is
		// recorded on it. A disk removed and re-added with the other value would
		// otherwise turn a retained disk deletable (or the reverse), so the
		// record is authoritative and the mismatch is refused. Removing the disk
		// or matching the record is what fixes it. Only a claim this disk owns is
		// governed by the record: a referenced claim carries whatever annotation
		// its creator left on it.
		if disk.Owned && disk.RetainKnown && disk.Retained != disk.Retain {
			findings = append(findings, vmSpecFinding{reason: reasonRetainFixed,
				message: fmt.Sprintf("data disk %s: retain is fixed at creation; the disk's claim was created with retain=%t",
					disk.Name, disk.Retained)})
		}
		// virtiofs has no read-only setting: the flag would be accepted and
		// silently ignored, and the guest would see a writable share. Refuse the
		// combination rather than render a disk that does not match the spec.
		if disk.ReadOnly && disk.Exists && disk.VolumeMode == corev1.PersistentVolumeFilesystem {
			findings = append(findings, vmSpecFinding{reason: reasonReadOnlyFilesystem,
				message: fmt.Sprintf("data disk %s: readOnly is not supported for a Filesystem claim; attach it as a Block claim or drop readOnly",
					disk.Name)})
		}
		if !disk.Owned || disk.Requested == nil {
			continue
		}
		switch {
		case disk.Size.Cmp(*disk.Requested) < 0:
			findings = append(findings, vmSpecFinding{reason: reasonShrinkNotSupported,
				message: fmt.Sprintf("data disk %s: size %s is below the disk's current size %s; a volume only grows",
					disk.Name, disk.Size.String(), disk.Requested.String())})
		case disk.Size.Cmp(*disk.Requested) > 0 && env.Spec.Running:
			findings = append(findings, vmSpecFinding{reason: reasonStopRequiredForResize,
				message: fmt.Sprintf("data disk %s: size changed from %s to %s while the environment is running; stop it to resize",
					disk.Name, disk.Requested.String(), disk.Size.String())})
		}
	}
	// P2 has no hotplug: adding, removing or re-shaping a disk takes effect only
	// while the guest is down (design §7.2).
	if finding, found := vmDiskChangeFindingForGuest(env, vm, disks, vmInstanceOwned(vmi)); found {
		findings = append(findings, finding)
	}
	// The clone is created once, from one image. A different image would leave
	// the old disk mounted while the rest of the pass assumed the new image's
	// properties, so it is refused rather than silently ignored.
	if image != nil && dv != nil {
		if namespace, name := dataVolumeCloneSource(dv); namespace != systemNamespace || name != goldenDataVolumeName(image.Name) {
			findings = append(findings, vmSpecFinding{reason: "ImageChangeUnsupported",
				message: fmt.Sprintf("spec.image %q differs from the image the system disk was cloned from; the disk is not replaced",
					env.Spec.Image)})
		}
	}
	findings = append(findings, vmReservedFieldFindings(env)...)
	findings = append(findings, vmGPUFindings(env, image)...)
	findings = append(findings, vmPortFindings(env)...)
	return findings
}

// vmDiskChangeFinding reports a data disk set the stored template does not
// carry while the environment asks for a running guest. The stored VM is what
// decides that, not the spec: a stop and a disk change in one edit leaves
// nothing to change, and the render pass writes the new template before it
// starts the VM again. A claim that does not exist yet has no resolved volume
// mode, so it cannot be compared: the provisional Filesystem guess is not a
// change the user made. A change refused while the guest ran is latched on the
// VM (::quarantineVM), because stopping the guest is how the refusal is
// enforced and the running flag it replaces was the evidence that the guest
// had the old template.
func vmDiskChangeFinding(env *aiv1alpha1.VMEnvironment, vm *unstructured.Unstructured,
	disks []vmDataDiskAttachment,
) (vmSpecFinding, bool) {
	refused := vm != nil && vm.GetAnnotations()[vmDiskChangeRefusedAnnotation] != ""
	return vmDiskChangeFindingForGuest(env, vm, disks, refused)
}

func vmDiskChangeFindingForGuest(env *aiv1alpha1.VMEnvironment, vm *unstructured.Unstructured,
	disks []vmDataDiskAttachment, guestPresent bool,
) (vmSpecFinding, bool) {
	refused := vm != nil && vm.GetAnnotations()[vmDiskChangeRefusedAnnotation] != ""
	// A record recreated for an instance that outlived its predecessor holds the
	// disks that instance is running rather than the ones the user is asking for,
	// so the verdict on the change has to be reached even though the record was
	// written stopped and the guest may already be gone. An instance that ran no
	// data disks records an empty set: that is a record too, and its presence is
	// what says so (::vmInstanceDataDiskSignatureAnnotation, ::vmInstanceRecorded).
	unrecorded := vmInstanceRecorded(vm)
	if !vmStoredRunning(vm) && !guestPresent && !refused && !unrecorded {
		return vmSpecFinding{}, false
	}
	if !env.Spec.Running {
		return vmSpecFinding{}, false
	}
	if vm == nil {
		// The record is gone while the instance it started survives, so nothing
		// records what the guest runs. This pass's job is the stop the lifecycle
		// recreates the record for (::vmRunningDecision), not a disk-change
		// verdict: refusing here would block that recovery, and there is no latch
		// to keep without a record either.
		return vmSpecFinding{}, false
	}
	storedSignature, mountPathRecorded := vmStoredDataDiskSignature(vm)
	knownDisks := vmDisksWithStoredModes(storedSignature, disks)
	if !vmDataDiskSignatureMatches(storedSignature, mountPathRecorded, knownDisks) {
		return vmSpecFinding{reason: reasonStopRequiredForDiskChange,
			message: "spec.dataDisks changed while the environment is running; stop it to apply the change"}, true
	}
	if refused {
		if missing := missingExternalVMDataDisk(disks); missing != "" {
			return vmSpecFinding{reason: reasonStopRequiredForDiskChange,
				message: fmt.Sprintf("the refused data disk change cannot be verified while PersistentVolumeClaim %s/%s is missing",
					env.Namespace, missing)}, true
		}
	}
	return vmSpecFinding{}, false
}

// vmStoredDataDiskMode returns the mode recorded for this named claim so an
// unresolved external PVC does not make an unchanged disk look reshaped.
func vmStoredDataDiskMode(signature, name, pvcName string) (corev1.PersistentVolumeMode, bool) {
	for entry := range strings.SplitSeq(signature, ",") {
		fields := strings.Split(entry, "|")
		if len(fields) < 3 || fields[0] != name || fields[2] != pvcName {
			continue
		}
		switch fields[1] {
		case vmDiskKindBlock:
			return corev1.PersistentVolumeBlock, true
		case vmDiskKindFilesystem:
			return corev1.PersistentVolumeFilesystem, true
		}
	}
	return "", false
}

// vmUnrecordedDiskChange reports whether this pass recreates a VirtualMachine
// whose predecessor was deleted while an instance it started survived, with the
// disks that instance carries differing from the spec's. The render can only
// write the spec, so the recreated record would say the guest runs disks it never
// ran and a later pass would read the change as no change; the instance itself is
// then the only record of what the guest runs
// (::vmInstanceDataDiskSignatureAnnotation). It also returns the lifecycle
// decision that recovery needs, since nothing in the spec asks for it: the guest
// is stopped — the record is written with running=false, carrying this pass's
// clock when none is in flight — so that the change lands only after the stop the
// user asks for.
func vmUnrecordedDiskChange(env *aiv1alpha1.VMEnvironment, vm, vmi *unstructured.Unstructured,
	disks []vmDataDiskAttachment, running bool, stopRequested string, now time.Time,
) (unrecorded, stop bool, clock string) {
	if vm != nil || !env.Spec.Running || !vmInstanceOwned(vmi) {
		return false, running, stopRequested
	}
	signature := vmInstanceDataDiskSignature(vmi)
	if vmDataDiskSignatureMatches(signature, false, vmDisksWithStoredModes(signature, disks)) {
		return false, running, stopRequested
	}
	if stopRequested == "" {
		stopRequested = now.UTC().Format(time.RFC3339)
	}
	return true, false, stopRequested
}

// vmRecoveredRecordAnnotations writes the record of what the guest runs onto the
// rendered VM's annotations. A pass that recreates a record its predecessor lost
// renders the spec's disks, which no guest has run: the instance's set replaces
// the render's own signature, and dropping that one leaves no second, false
// record on the object (::vmStoredDataDiskSignature). An instance that ran no
// data disks records an empty set, which is a record like any other
// (::vmInstanceRecorded).
func vmRecoveredRecordAnnotations(annotations map[string]string, vmi *unstructured.Unstructured,
	unrecorded bool,
) map[string]string {
	if !unrecorded {
		return annotations
	}
	delete(annotations, vmDataDiskSignatureAnnotation)
	annotations[vmInstanceDataDiskSignatureAnnotation] = vmInstanceDataDiskSignature(vmi)
	return annotations
}

// vmRefusalLifted reports whether a latched disk-change refusal no longer
// applies: the user stopped the environment, or the stored signature matches
// the spec. A referenced claim that does not exist yet has no resolved volume
// mode, so the signatures cannot be compared and its return is not evidence of
// a revert: the latch is kept until the claim is back (::vmDiskChangeFinding).
// A record recreated for an instance that outlived its predecessor is released
// the same way, against the disks that instance carries
// (::vmInstanceDataDiskSignatureAnnotation). That record's presence is what marks
// it, whatever it holds: an empty set is not the absence of one
// (::vmInstanceRecorded).
func vmRefusalLifted(env *aiv1alpha1.VMEnvironment, vm *unstructured.Unstructured, disks []vmDataDiskAttachment) bool {
	if vm == nil {
		return false
	}
	latched := vm.GetAnnotations()[vmDiskChangeRefusedAnnotation] != "" || vmInstanceRecorded(vm)
	if !latched {
		return false
	}
	if !env.Spec.Running {
		return true
	}
	storedSignature, mountPathRecorded := vmStoredDataDiskSignature(vm)
	return missingExternalVMDataDisk(disks) == "" && vmDataDiskSignatureMatches(storedSignature, mountPathRecorded, disks)
}

// vmReservedFieldFindings reports the spec fields a later story owns. They are
// refused rather than silently dropped, so a spec never claims what the
// platform did not apply.
func vmReservedFieldFindings(env *aiv1alpha1.VMEnvironment) []vmSpecFinding {
	findings := []vmSpecFinding{}
	if env.Spec.Resources.Memory == "" {
		findings = append(findings, vmSpecFinding{reason: "ResourcesIncomplete",
			message: "spec.resources.memory is required"})
	}
	if env.Spec.Network != nil && env.Spec.Network.RDMAEnabled && env.Spec.Network.RDMAType == aiv1alpha1.RDMATypeInfiniBand {
		findings = append(findings, vmSpecFinding{reason: reasonRdmaTypeNotSupported, message: vmRDMAInfiniBandMessage})
	}
	return findings
}

// vmFindingsMessageLimit bounds the condition message well below the CRD's
// 32768-character limit for metav1.Condition.Message. spec.ports has no item
// limit and each name has no length limit, so an unbounded join would make the
// Accepted status write fail.
const vmFindingsMessageLimit = 8192

// vmFindingsOmittedReserve leaves room for the suffix naming the omitted
// findings, so the bounded message never crosses the limit.
const vmFindingsOmittedReserve = 24

// vmFindingsMessage joins the finding messages under vmFindingsMessageLimit and
// names how many findings were omitted. The first finding's reason is recorded
// separately, so a message that starts past the limit keeps a truncated first
// message rather than dropping every detail.
func vmFindingsMessage(findings []vmSpecFinding) string {
	if len(findings) == 0 {
		return ""
	}
	var b strings.Builder
	kept := 0
	for i, finding := range findings {
		separator := ""
		if i > 0 {
			separator = "; "
		}
		if b.Len()+len(separator)+len(finding.message) > vmFindingsMessageLimit-vmFindingsOmittedReserve {
			break
		}
		b.WriteString(separator)
		b.WriteString(finding.message)
		kept++
	}
	if kept == 0 {
		suffix := ""
		if len(findings) > 1 {
			suffix = fmt.Sprintf("; and %d more", len(findings)-1)
		}
		return vmTruncateUTF8(findings[0].message, vmFindingsMessageLimit-len(suffix)) + suffix
	}
	if omitted := len(findings) - kept; omitted > 0 {
		fmt.Fprintf(&b, "; and %d more", omitted)
	}
	return b.String()
}

// vmTruncateUTF8 cuts s to at most max bytes without splitting a UTF-8 rune.
func vmTruncateUTF8(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// vmPlatformState is the result of the platform preflight.
type vmPlatformState struct {
	ready   bool
	fatal   bool
	reason  string
	message string
}

// vmPlatformCheck verifies what the environment needs from the platform before
// any derived object is rendered: KubeVirt and CDI serve their kinds, KubeVirt
// is new enough, and the disk's storage class exists. An absent CRD is a
// pending condition — installing it makes the environment progress — while a
// missing storage class is fatal until an administrator acts.
func (r *VMEnvironmentReconciler) vmPlatformCheck(ctx context.Context, cfg VMEnvironmentControllerConfig) vmPlatformState {
	if !virtualMachineKindServed(r.RESTMapper) {
		return vmPlatformState{reason: reasonPlatformNotReady, message: "The cluster does not serve KubeVirt VirtualMachines; install KubeVirt to run VM environments"}
	}
	if !dataVolumeKindServed(r.RESTMapper) {
		return vmPlatformState{reason: reasonPlatformNotReady, message: "The cluster does not serve CDI DataVolumes; install CDI to clone VM images"}
	}

	kubeVirt := &unstructured.Unstructured{}
	kubeVirt.SetGroupVersionKind(kubeVirtGVK)
	err := r.Get(ctx, types.NamespacedName{Namespace: cfg.KubeVirtNamespace, Name: cfg.KubeVirtName}, kubeVirt)
	switch {
	case meta.IsNoMatchError(err):
		return vmPlatformState{reason: reasonPlatformNotReady, message: "The cluster does not serve the KubeVirt installation resource"}
	case apierrors.IsNotFound(err):
		return vmPlatformState{reason: reasonPlatformNotReady,
			message: fmt.Sprintf("KubeVirt is not deployed in %s", cfg.KubeVirtNamespace)}
	case err != nil:
		return vmPlatformState{reason: reasonPlatformNotReady, message: err.Error()}
	}
	version, _, _ := unstructured.NestedString(kubeVirt.Object, "status", "observedKubeVirtVersion")
	if version == "" {
		return vmPlatformState{reason: reasonPlatformNotReady, message: "KubeVirt has not reported its version yet"}
	}
	if !kubeVirtVersionAtLeast(version) {
		return vmPlatformState{reason: reasonPlatformNotReady,
			message: fmt.Sprintf("KubeVirt %s is below the required %s", version, kubeVirtVersionFloor)}
	}

	var storageClass storagev1.StorageClass
	err = r.Get(ctx, types.NamespacedName{Name: cfg.DiskStorageClass}, &storageClass)
	switch {
	case apierrors.IsNotFound(err):
		return vmPlatformState{fatal: true, reason: "StorageUnavailable",
			message: fmt.Sprintf("StorageClass %q does not exist", cfg.DiskStorageClass)}
	case err != nil:
		return vmPlatformState{reason: reasonPlatformNotReady, message: err.Error()}
	}
	return vmPlatformState{ready: true, reason: reasonReady, message: "The virtualization platform is ready"}
}

// virtualMachineKindServed reports whether the cluster serves KubeVirt's
// VirtualMachine kind, without failing startup when it does not.
func virtualMachineKindServed(mapper meta.RESTMapper) bool {
	if mapper == nil {
		return false
	}
	_, err := mapper.RESTMapping(virtualMachineGVK.GroupKind(), virtualMachineGVK.Version)
	return err == nil
}

// virtualMachineInstanceKindServed reports whether the cluster serves KubeVirt's
// VirtualMachineInstance kind. KubeVirt ships both CRDs, but a partial install
// must not stop the manager: the VMI watch is registered only when its kind is
// there.
func virtualMachineInstanceKindServed(mapper meta.RESTMapper) bool {
	if mapper == nil {
		return false
	}
	_, err := mapper.RESTMapping(virtualMachineInstanceGVK.GroupKind(), virtualMachineInstanceGVK.Version)
	return err == nil
}

// virtualMachineInstanceMigrationKindServed reports whether the cluster serves
// KubeVirt's VirtualMachineInstanceMigration kind.
func virtualMachineInstanceMigrationKindServed(mapper meta.RESTMapper) bool {
	if mapper == nil {
		return false
	}
	_, err := mapper.RESTMapping(virtualMachineInstanceMigrationGVK.GroupKind(), virtualMachineInstanceMigrationGVK.Version)
	return err == nil
}

// kubeVirtVersionAtLeast reports whether version meets the floor.
func kubeVirtVersionAtLeast(version string) bool {
	parsed, err := utilversion.ParseGeneric(strings.TrimPrefix(version, "v"))
	if err != nil {
		return false
	}
	return parsed.AtLeast(utilversion.MustParseGeneric(kubeVirtVersionFloor))
}

// vmSystemDiskState is the storage step's result.
type vmSystemDiskState struct {
	phase   string
	message string
	ready   bool
	// resizing is true when the disk is usable but its capacity has not caught
	// up with the spec yet.
	resizing bool
}

// reconcileSystemDisk creates the system disk's clone once the image's golden
// disk is usable, and reports the clone's progress on status.systemDisk.
func (r *VMEnvironmentReconciler) reconcileSystemDisk(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment, image *aiv1alpha1.VMImage, dv *unstructured.Unstructured, cfg VMEnvironmentControllerConfig, guestRunning bool) vmSystemDiskState {
	status := &aiv1alpha1.VMDiskStatus{
		Name:    vmSystemDiskName,
		PVCName: vmRootDiskName(env),
		Phase:   diskPhaseImporting,
		// The fact that the disk held data outlives the pass that reports
		// Importing, so a claim lost after a replacement pass still counts as
		// data loss. A stored Ready predates the field and implies it.
		Provisioned: env.Status.SystemDisk != nil &&
			(env.Status.SystemDisk.Provisioned || env.Status.SystemDisk.Phase == diskPhaseReady),
	}
	desired.Status.SystemDisk = status

	if image == nil {
		return vmSystemDiskState{phase: reasonImageNotAllowed, message: fmt.Sprintf("VMImage %q is not in the catalogue", env.Spec.Image)}
	}
	imageReady := meta.FindStatusCondition(image.Status.Conditions, aiv1alpha1.ConditionReady)
	if imageReady == nil || imageReady.Status != metav1.ConditionTrue {
		reason := "Importing"
		message := "The image's golden disk is being imported"
		if imageReady != nil {
			reason = imageReady.Reason
			message = imageReady.Message
		}
		status.Message = message
		return vmSystemDiskState{phase: reason, message: message}
	}

	if dv == nil {
		// The DataVolume is gone. A claim still under the derived name cannot be
		// shown to be this environment's: with no DataVolume there is nothing to
		// compare the claim's controller reference against, and cloning over it
		// would bind — or overwrite — whatever data it holds. That is a conflict
		// for the user to resolve, not a disk to recreate. Only a claim that is
		// gone with the DataVolume is a loss this pass accepts. The read goes
		// through the API server: a cache that has not observed the claim yet
		// would report a false loss.
		var reader client.Reader = r.Client
		if r.APIReader != nil {
			reader = r.APIReader
		}
		var claim corev1.PersistentVolumeClaim
		err := reader.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: vmRootDiskName(env)}, &claim)
		switch {
		case apierrors.IsNotFound(err):
			if status.Provisioned {
				r.recordVMDataLost(env)
			}
		case err != nil:
			return vmSystemDiskState{phase: diskPhaseFailed, message: err.Error()}
		default:
			message := fmt.Sprintf("PersistentVolumeClaim %s/%s exists without the DataVolume that created it; "+
				"it is not adopted as the system disk", claim.Namespace, claim.Name)
			status.Phase = diskPhaseFailed
			status.Message = message
			return vmSystemDiskState{phase: diskPhaseFailed, message: message}
		}
		clone := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), cfg.DiskStorageClass)
		// A retained disk outlives the environment. An owner reference is what
		// would let the garbage collector take the DataVolume — and, through
		// CDI, its claim — with the environment; without one the disk stays.
		if !env.Spec.SystemDisk.Retain {
			if err := ctrl.SetControllerReference(env, clone, r.Scheme); err != nil {
				return vmSystemDiskState{phase: diskPhaseFailed, message: err.Error()}
			}
		}
		if err := r.Create(ctx, clone); err != nil && !apierrors.IsAlreadyExists(err) {
			return vmSystemDiskState{phase: diskPhaseFailed, message: err.Error()}
		}
		status.Message = vmDiskCloningMessage
		return vmSystemDiskState{phase: diskPhaseImporting, message: vmDiskCloningMessage}
	}

	if dv != nil && env.Spec.SystemDisk.Retain && dv.GetLabels()[vmDiskRoleLabelKey] == "" {
		// A retained disk written before the role label existed is adopted on
		// name and environment label alone (::vmRetainedDiskProbe); the label is
		// added here so the identity the next deletion relies on is complete.
		if err := r.adoptVMDiskLabels(ctx, dv); err != nil {
			status.Phase = diskPhaseFailed
			status.Message = err.Error()
			return vmSystemDiskState{phase: diskPhaseFailed, message: err.Error()}
		}
	}

	state := dataVolumeState(dv)
	status.ImportProgress = state.progress
	switch state.phase {
	case diskPhaseReady:
		// A finished DataVolume promises a claim; one that has gone was deleted
		// underneath it.
		return r.settleSystemDisk(ctx, env, dv, status, guestRunning)
	case diskPhaseFailed:
		status.Phase = diskPhaseFailed
		status.Message = state.message
		return vmSystemDiskState{phase: diskPhaseFailed, message: state.message}
	default:
		status.Message = state.message
		if status.Message == "" {
			status.Message = vmDiskCloningMessage
		}
		return vmSystemDiskState{phase: diskPhaseImporting, message: status.Message}
	}
}

// settleSystemDisk handles a system disk whose clone has finished. A claim that
// has gone takes the guest's data with it, so the clone is made again from the
// image — this is the one place data loss is accepted. A claim the spec has
// outgrown is raised instead, which is the offline grow.
func (r *VMEnvironmentReconciler) settleSystemDisk(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	dv *unstructured.Unstructured, status *aiv1alpha1.VMDiskStatus, guestRunning bool,
) vmSystemDiskState {
	// The read goes through the API server: a cache that has the finished
	// DataVolume but not yet the claim would report a false loss.
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	var claim corev1.PersistentVolumeClaim
	err := reader.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: vmRootDiskName(env)}, &claim)
	switch {
	case apierrors.IsNotFound(err):
		if status.Provisioned {
			r.recordVMDataLost(env)
		}
		// The finished DataVolume would never make a new claim; removing it is
		// what sends CDI back through the clone.
		if err := r.Delete(ctx, dv); err != nil && !apierrors.IsNotFound(err) {
			status.Phase = diskPhaseFailed
			status.Message = err.Error()
			return vmSystemDiskState{phase: diskPhaseFailed, message: err.Error()}
		}
		status.Message = vmDiskLostMessage
		return vmSystemDiskState{phase: diskPhaseImporting, message: vmDiskLostMessage}
	case err != nil:
		status.Phase = diskPhaseFailed
		status.Message = err.Error()
		return vmSystemDiskState{phase: diskPhaseFailed, message: err.Error()}
	}
	status.Phase = diskPhaseReady
	status.Provisioned = true
	resizing, err := r.growVMSystemDisk(ctx, env, &claim, guestRunning)
	switch {
	case err != nil:
		status.Phase = diskPhaseFailed
		status.Message = err.Error()
		return vmSystemDiskState{phase: diskPhaseFailed, message: err.Error()}
	case resizing:
		status.Phase = diskPhaseResizing
		status.Message = fmt.Sprintf("Growing %s to %s", claim.Name, env.Spec.SystemDisk.Size.String())
		return vmSystemDiskState{phase: diskPhaseResizing, message: status.Message, ready: true, resizing: true}
	}
	return vmSystemDiskState{phase: diskPhaseReady, ready: true}
}

// growVMSystemDisk raises the root claim's storage request to the spec's size
// and reports whether the volume has not reached it yet. Shrinking was refused
// by the spec gate, and a change is only applied while stopped, so the only
// case left is a grow: the guest's boot script then extends the filesystem. A
// guest that is still shutting down keeps its claim open, so the growth waits
// for the pass after it is gone.
func (r *VMEnvironmentReconciler) growVMSystemDisk(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	claim *corev1.PersistentVolumeClaim, guestRunning bool,
) (bool, error) {
	size := env.Spec.SystemDisk.Size
	requested, ok := claim.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok {
		return false, nil
	}
	switch size.Cmp(requested) {
	case 1:
		if guestRunning {
			return false, nil
		}
		patch := client.MergeFrom(claim.DeepCopy())
		claim.Spec.Resources.Requests[corev1.ResourceStorage] = size
		if err := r.Patch(ctx, claim, patch); err != nil {
			return false, err
		}
		return true, nil
	case 0:
		capacity, ok := claim.Status.Capacity[corev1.ResourceStorage]
		return ok && capacity.Cmp(size) < 0, nil
	}
	return false, nil
}

// adoptVMDiskLabels stamps the role label onto a system disk retained before
// the label existed. Only metadata is written: the DataVolume's spec belongs to
// the clone already under way, not to this repair.
func (r *VMEnvironmentReconciler) adoptVMDiskLabels(ctx context.Context, disk *unstructured.Unstructured) error {
	patch := client.MergeFrom(disk.DeepCopy())
	labels := disk.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[vmDiskRoleLabelKey] = vmSystemDiskRoleValue
	disk.SetLabels(labels)
	return r.Patch(ctx, disk, patch)
}

// dataVolumeCloneSource is the claim a DataVolume was cloned from, empty when
// it records none.
func dataVolumeCloneSource(dv *unstructured.Unstructured) (namespace, name string) {
	if dv == nil {
		return "", ""
	}
	namespace, _, _ = unstructured.NestedString(dv.Object, specField, "source", "pvc", namespaceField)
	name, _, _ = unstructured.NestedString(dv.Object, specField, "source", "pvc", nameField)
	return namespace, name
}

// vmKeysMissingMessage names the Secret and entry the environment waited on:
// the user's selector when the spec has one, otherwise the keypair Secret the
// platform mints.
func vmKeysMissingMessage(env *aiv1alpha1.VMEnvironment) string {
	name, key := vmSSHClientKeySecretName(env), sshClientPubKeyKey
	if env.Spec.SSH != nil && env.Spec.SSH.AuthorizedKeysSecret != nil {
		name, key = env.Spec.SSH.AuthorizedKeysSecret.Name, env.Spec.SSH.AuthorizedKeysSecret.Key
	}
	return fmt.Sprintf("Secret %s/%s does not hold the authorized key entry %s", env.Namespace, name, key)
}

func vmKeysMissingBlocker(env *aiv1alpha1.VMEnvironment) *vmAssetBlocker {
	return &vmAssetBlocker{reason: reasonAuthorizedKeysMissing, message: vmKeysMissingMessage(env)}
}

// vmPasswordMissingMessage names the Secret and entry the environment waited
// on: the user's selector when the spec has one, otherwise the password Secret
// the platform mints.
func vmPasswordMissingMessage(env *aiv1alpha1.VMEnvironment) string {
	name, key := vmSSHPasswordSecretName(env), vmSSHPasswordKey
	if selector := env.Spec.SSH.PasswordAuth.PasswordSecret; selector != nil {
		name, key = selector.Name, selector.Key
	}
	return fmt.Sprintf("Secret %s/%s does not hold the password entry %s", env.Namespace, name, key)
}

// vmSecretConflict reports a same-name Secret this environment does not
// control: adopting it would hand the guest's credentials to, or take them
// from, another workload.
func vmSecretConflict(env *aiv1alpha1.VMEnvironment, name string) error {
	return &vmNameConflictError{conflict: vmNameConflict{
		kind: secretKind, name: name,
		message: fmt.Sprintf("Secret %s/%s already exists and is not controlled by this environment", env.Namespace, name),
	}}
}

// reconcileSSHKeyMaterial resolves the public keys cloud-init installs. It
// returns blocked when the user's Secret (or the named key) is absent, which
// the caller reports and waits on.
func (r *VMEnvironmentReconciler) reconcileSSHKeyMaterial(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment) ([]string, *vmAssetBlocker, error) {
	if !vmSSHEnabled(env) {
		desired.Status.SSHClientKeySecret = nil
		return nil, nil, nil
	}
	if env.Spec.SSH != nil && env.Spec.SSH.AuthorizedKeysSecret != nil {
		selector := env.Spec.SSH.AuthorizedKeysSecret
		var secret corev1.Secret
		err := r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: selector.Name}, &secret)
		if apierrors.IsNotFound(err) {
			return nil, vmKeysMissingBlocker(env), nil
		}
		if err != nil {
			return nil, nil, err
		}
		value := secret.Data[selector.Key]
		if len(value) == 0 {
			return nil, vmKeysMissingBlocker(env), nil
		}
		desired.Status.SSHClientKeySecret = nil
		keys := []string{}
		for line := range strings.SplitSeq(string(value), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				keys = append(keys, line)
			}
		}
		return keys, nil, nil
	}

	// No user-supplied keys: the platform mints an ed25519 keypair once and
	// keeps it, so the private half a user downloaded stays valid.
	name := vmSSHClientKeySecretName(env)
	var secret corev1.Secret
	err := r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &secret)
	if apierrors.IsNotFound(err) {
		privPEM, pubOpenSSH, err := generateSSHKeyPair()
		if err != nil {
			return nil, nil, err
		}
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace, Labels: vmLabels(env.Name)},
			Type:       corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				sshClientKeyKey:    privPEM,
				sshClientPubKeyKey: pubOpenSSH,
			},
		}
		if err := ctrl.SetControllerReference(env, &secret, r.Scheme); err != nil {
			return nil, nil, err
		}
		if err := r.Create(ctx, &secret); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return nil, nil, err
			}
			// The cached read missed a Secret that already exists: the stored
			// keypair is the one that was persisted, so it is the one to use.
			// Rendering the generated key would hand cloud-init a public half
			// that no Secret holds.
			if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &secret); err != nil {
				return nil, nil, err
			}
			if !vmOwnedBy(&secret, env) {
				return nil, nil, vmSecretConflict(env, name)
			}
		}
	} else if err != nil {
		return nil, nil, err
	} else if !vmOwnedBy(&secret, env) {
		return nil, nil, vmSecretConflict(env, name)
	}

	desired.Status.SSHClientKeySecret = &corev1.SecretReference{Name: name, Namespace: env.Namespace}
	if len(secret.Data[sshClientPubKeyKey]) == 0 {
		return nil, vmKeysMissingBlocker(env), nil
	}
	return []string{strings.TrimSpace(string(secret.Data[sshClientPubKeyKey]))}, nil, nil
}

// reconcileSSHPassword resolves the login password when spec.ssh.passwordAuth
// is set: the user's Secret at the key their selector names, or the Secret the
// platform mints. Only the SHA-512 crypt hash is returned — the plaintext never
// leaves the source Secret and this process's memory.
func (r *VMEnvironmentReconciler) reconcileSSHPassword(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment) (string, *vmAssetBlocker, error) {
	if !vmSSHEnabled(env) || env.Spec.SSH == nil || env.Spec.SSH.PasswordAuth == nil {
		desired.Status.SSHPasswordSecret = nil
		return "", nil, nil
	}
	password, blocked, err := r.vmLoginPassword(ctx, env, desired)
	if blocked != nil || err != nil {
		return "", blocked, err
	}
	if len(password) == 0 || len(password) > maxVMSSHPasswordBytes {
		return "", &vmAssetBlocker{reason: reasonPasswordInvalid,
			message: fmt.Sprintf("The password must be non-empty and at most %d bytes", maxVMSSHPasswordBytes)}, nil
	}
	hash, err := vmPasswordHash(env, password)
	if err != nil {
		return "", nil, err
	}
	return hash, nil, nil
}

// vmLoginPassword reads the password from the user's Secret, or mints it into
// the environment's own. The value is returned only to be hashed; it is never
// put in an error, a status field or a descriptor.
func (r *VMEnvironmentReconciler) vmLoginPassword(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment) ([]byte, *vmAssetBlocker, error) {
	if selector := env.Spec.SSH.PasswordAuth.PasswordSecret; selector != nil {
		desired.Status.SSHPasswordSecret = nil
		var secret corev1.Secret
		err := r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: selector.Name}, &secret)
		if apierrors.IsNotFound(err) {
			return nil, &vmAssetBlocker{reason: reasonPasswordSecretMissing, message: vmPasswordMissingMessage(env)}, nil
		}
		if err != nil {
			return nil, nil, err
		}
		// A missing key is the Secret not carrying a password at all; a key
		// present but empty is a password the user has not filled in yet, which
		// the caller refuses as invalid.
		password, ok := secret.Data[selector.Key]
		if !ok {
			return nil, &vmAssetBlocker{reason: reasonPasswordSecretMissing, message: vmPasswordMissingMessage(env)}, nil
		}
		return password, nil, nil
	}

	// No user-supplied Secret: the platform mints the password once and keeps
	// it, so the value a user has already retrieved stays valid.
	name := vmSSHPasswordSecretName(env)
	var secret corev1.Secret
	err := r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &secret)
	if apierrors.IsNotFound(err) {
		password, err := generateVMSSHPassword()
		if err != nil {
			return nil, nil, err
		}
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace, Labels: vmLabels(env.Name)},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{vmSSHPasswordKey: []byte(password)},
		}
		if err := ctrl.SetControllerReference(env, &secret, r.Scheme); err != nil {
			return nil, nil, err
		}
		if err := r.Create(ctx, &secret); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return nil, nil, err
			}
			// The cached read missed a Secret that already exists: the stored
			// password is the one its owner may hold, so it is the one to hash.
			if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &secret); err != nil {
				return nil, nil, err
			}
			if !vmOwnedBy(&secret, env) {
				return nil, nil, vmSecretConflict(env, name)
			}
		}
	} else if err != nil {
		return nil, nil, err
	} else if !vmOwnedBy(&secret, env) {
		return nil, nil, vmSecretConflict(env, name)
	}
	desired.Status.SSHPasswordSecret = &corev1.SecretReference{Name: name, Namespace: env.Namespace}
	// An owned Secret that has lost its entry is not a password: report it as
	// missing, not as an empty value the user could correct in place.
	password, ok := secret.Data[vmSSHPasswordKey]
	if !ok {
		return nil, &vmAssetBlocker{reason: reasonPasswordSecretMissing, message: vmPasswordMissingMessage(env)}, nil
	}
	return password, nil, nil
}

// vmPasswordHash renders the password in the form the cloud-init chpasswd entry
// accepts: SHA-512 crypt. The salt is derived from the environment's identity
// rather than drawn at random, so the hash — and with it the cloud-init Secret
// — is stable across passes.
func vmPasswordHash(env *aiv1alpha1.VMEnvironment, password []byte) (string, error) {
	sum := sha256.Sum256([]byte(string(env.UID) + "/" + env.Namespace + "/" + env.Name))
	hash, err := sha512_crypt.New().Generate(password, []byte("$6$"+hex.EncodeToString(sum[:8])))
	if err != nil {
		return "", fmt.Errorf("hashing the login password: %w", err)
	}
	return hash, nil
}

// generateVMSSHPassword returns a random login password. The base64 URL-safe
// alphabet keeps it typeable, and the 32 random bytes behind it make the 24
// kept characters carry 144 bits of entropy.
func generateVMSSHPassword() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf)[:vmMintedPasswordLength], nil
}

// applyCloudInit creates or updates the cloud-init Secret.
func (r *VMEnvironmentReconciler) applyCloudInit(ctx context.Context, env *aiv1alpha1.VMEnvironment, keys []string, passwordHash string,
	cfg VMEnvironmentControllerConfig, disks []vmDataDiskAttachment, roce *vmRoCEAttachment,
) error {
	desired := newCloudInitSecretWithRoCE(env, keys, passwordHash, cfg.DNSServers, cfg.NTPServers, cfg.ClusterCIDRs, disks, roce)
	if err := ctrl.SetControllerReference(env, desired, r.Scheme); err != nil {
		return err
	}
	existing := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		_, err := r.createVMObject(ctx, env, secretKind, desired, func() client.Object { return &corev1.Secret{} })
		return err
	}
	if err != nil {
		return err
	}
	if !vmOwnedBy(existing, env) {
		return fmt.Errorf("secret %s/%s already exists and is not controlled by this environment", env.Namespace, desired.Name)
	}
	vmMergeObjectMeta(existing, desired)
	// The labels are part of the desired state: the environment label is what
	// the orphan sweep and the teardown's final list select on, so a Secret that
	// lost it must be written back even when its data is unchanged.
	if apiequality.Semantic.DeepEqual(existing.Data, desired.Data) &&
		apiequality.Semantic.DeepEqual(existing.Labels, desired.Labels) {
		return nil
	}
	desired.ResourceVersion = existing.ResourceVersion
	return r.Update(ctx, desired)
}

// applyVirtualMachine creates or updates the VM. The spec is compared by the
// desired hash, not DeepEqual: the API server and KubeVirt's webhook default
// fields this controller does not write. The controller-owned annotations are
// compared exactly, so a cleared restart or stop clock is written back.
func (r *VMEnvironmentReconciler) applyVirtualMachine(ctx context.Context, env *aiv1alpha1.VMEnvironment, existing, desired *unstructured.Unstructured) error {
	if err := ctrl.SetControllerReference(env, desired, r.Scheme); err != nil {
		return err
	}
	if existing == nil {
		created, err := r.createVMObject(ctx, env, "VirtualMachine", desired, func() client.Object { return newVirtualMachineObject() })
		if err != nil {
			return err
		}
		if created {
			r.recordVMCreated(env)
		}
		return nil
	}
	if !vmOwnedBy(existing, env) {
		return fmt.Errorf("VirtualMachine %s/%s already exists and is not controlled by this environment", env.Namespace, env.Name)
	}
	wantHash, _, _ := unstructured.NestedString(desired.Object, metadataField, annotationsField, vmSpecHashAnnotation)
	gotHash, _, _ := unstructured.NestedString(existing.Object, metadataField, annotationsField, vmSpecHashAnnotation)
	_, changed := vmMergedAnnotations(existing, desired)
	if wantHash == gotHash && !changed {
		return nil
	}

	// The VM is re-read before the write: the pass read it at its start, and
	// preflight and asset steps can take long enough for KubeVirt to have moved
	// it on.
	latest := newVirtualMachineObject()
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), latest)
	if apierrors.IsNotFound(err) {
		return nil // the next pass creates it
	}
	if err != nil {
		return err
	}
	if !vmOwnedBy(latest, env) {
		return fmt.Errorf("VirtualMachine %s/%s already exists and is not controlled by this environment", env.Namespace, env.Name)
	}
	annotations, _ := vmMergedAnnotations(latest, desired)
	latest.Object[specField] = desired.Object[specField]
	latest.SetAnnotations(annotations)
	return r.Update(ctx, latest)
}

// vmMergedAnnotations merges the controller-owned lifecycle annotations onto an
// existing VM's, reporting whether the result differs from what is stored.
func vmMergedAnnotations(existing, desired *unstructured.Unstructured) (map[string]string, bool) {
	annotations := map[string]string{}
	maps.Copy(annotations, existing.GetAnnotations())
	for _, key := range []string{vmSpecHashAnnotation, vmRestartProcessedAnnotation, vmStopRequestedAnnotation} {
		delete(annotations, key)
	}
	// A stop request is keyed by a whole-second timestamp, so a new request can
	// carry the same value as the one an earlier completion names. Writing a new
	// request drops that completion with it, leaving no record a later pass could
	// mistake for this stop's outcome.
	if requested := desired.GetAnnotations()[vmStopRequestedAnnotation]; requested != "" &&
		requested != existing.GetAnnotations()[vmStopRequestedAnnotation] {
		for _, key := range []string{vmStopCompletedAnnotation, vmStopCompletedOutcomeAnnotation, vmStopCompletedForAnnotation} {
			delete(annotations, key)
		}
	}
	maps.Copy(annotations, desired.GetAnnotations())
	return annotations, !apiequality.Semantic.DeepEqual(annotations, existing.GetAnnotations())
}

// vmControllerAnnotations merges the controller-owned lifecycle annotations
// onto the rendered VM's annotations.
func vmControllerAnnotations(base map[string]string, processed, stopRequested string) map[string]string {
	annotations := map[string]string{}
	maps.Copy(annotations, base)
	if processed != "" {
		annotations[vmRestartProcessedAnnotation] = processed
	}
	if stopRequested != "" {
		annotations[vmStopRequestedAnnotation] = stopRequested
	}
	return annotations
}

// applyVMSSHService creates or updates the Service in front of sshd.
func (r *VMEnvironmentReconciler) applyVMSSHService(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	desired := newVMSSHService(env)
	if err := ctrl.SetControllerReference(env, desired, r.Scheme); err != nil {
		return err
	}
	existing := &corev1.Service{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		_, err := r.createVMObject(ctx, env, "Service", desired, func() client.Object { return &corev1.Service{} })
		return err
	}
	if err != nil {
		return err
	}
	if !vmOwnedBy(existing, env) {
		return fmt.Errorf("service %s/%s already exists and is not controlled by this environment", env.Namespace, env.Name)
	}
	vmMergeObjectMeta(existing, desired)
	// The labels are part of the desired state: the environment label is what the
	// teardown's lists select on, so a Service that lost it must be written back
	// even when its selector and ports are unchanged. Annotations are compared
	// for the same reason — a hand-removed one would otherwise never return.
	if apiequality.Semantic.DeepEqual(existing.Spec.Selector, desired.Spec.Selector) &&
		apiequality.Semantic.DeepEqual(existing.Spec.Ports, desired.Spec.Ports) &&
		apiequality.Semantic.DeepEqual(existing.Labels, desired.Labels) &&
		apiequality.Semantic.DeepEqual(existing.Annotations, desired.Annotations) {
		return nil
	}
	// The update carries only the fields this controller authors. A Service
	// carries spec settings it does not write — SessionAffinity, for one — and
	// writing the freshly rendered object would reset them to the defaults.
	updated := existing.DeepCopy()
	updated.Spec.Selector = desired.Spec.Selector
	updated.Spec.Ports = desired.Spec.Ports
	updated.Labels = desired.GetLabels()
	updated.Annotations = desired.GetAnnotations()
	return r.Update(ctx, updated)
}

// quarantineVM withdraws a running workload whose spec the controller refuses.
// The user's spec is untouched; the derived VM is stopped so the phase Failed
// reflects that nothing is running. A refused disk change is latched on the VM
// in the same write: the stop is what enforces the refusal, and the running
// flag it clears is what told the next pass the guest had the old template.
func (r *VMEnvironmentReconciler) quarantineVM(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vm *unstructured.Unstructured, refuseDiskChange bool, now time.Time,
) error {
	if vm == nil {
		return nil
	}
	if !vmOwnedBy(vm, env) {
		return nil // the conflict path reports the foreign object; do not touch it
	}
	latch := refuseDiskChange && vm.GetAnnotations()[vmDiskChangeRefusedAnnotation] == ""
	if !latch && !vmStoredRunning(vm) && vm.GetAnnotations()[vmStopRequestedAnnotation] != "" {
		return nil // already on its way down, with the clock that bounds it
	}
	latest := newVirtualMachineObject()
	err := r.Get(ctx, client.ObjectKeyFromObject(vm), latest)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !vmOwnedBy(latest, env) {
		return nil
	}
	changed := false
	if vmStoredRunning(latest) {
		if err := unstructured.SetNestedField(latest.Object, false, specField, "running"); err != nil {
			return err
		}
		// The hash described the spec before this write. Dropping it makes the next
		// pass re-apply the desired spec once the user clears the finding, instead
		// of matching a hash that still says running=true over a VM that is stopped.
		unstructured.RemoveNestedField(latest.Object, metadataField, annotationsField, vmSpecHashAnnotation)
		changed = true
	}
	annotations := latest.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	if latch && annotations[vmDiskChangeRefusedAnnotation] == "" {
		annotations[vmDiskChangeRefusedAnnotation] = vmDiskChangeRefusedValue
		changed = true
	}
	if !vmStoredRunning(latest) && annotations[vmStopRequestedAnnotation] == "" {
		// The pass that would have started the stop clock is the pass this refusal
		// stopped, so start it here. The stored flag cannot say whether an instance
		// survived the record it belongs to, and a stop with no clock has no
		// deadline: without one, a guest that ignores the graceful window would
		// outlive the quarantine holding the refused change off
		// (::finishQuarantinedVMStop).
		annotations[vmStopRequestedAnnotation] = now.UTC().Format(time.RFC3339)
		changed = true
	}
	if !changed {
		return nil
	}
	latest.SetAnnotations(annotations)
	return r.Update(ctx, latest)
}

// finishQuarantinedVMStop carries out the stop the quarantine performs. A
// refused pass returns before the lifecycle, so the force-stop deadline that
// would have bounded the guest is enforced here instead: a guest that ignores
// its graceful window must not outlive the quarantine simply because the pass
// stopped where it did. Only this environment's own instance is touched, and
// nothing the spec refused is rendered or cleared.
func (r *VMEnvironmentReconciler) finishQuarantinedVMStop(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	vmi *unstructured.Unstructured, cfg VMEnvironmentControllerConfig, now time.Time,
) error {
	if !vmInstanceOwned(vmi) {
		return nil
	}
	// Read through to the API server: the quarantine wrote the stop clock this
	// read needs, and the cache can lag a write made in this pass.
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	vm := newVirtualMachineObject()
	err := reader.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: env.Name}, vm)
	if apierrors.IsNotFound(err) {
		// The record is gone while the instance it started survives. The lifecycle
		// recreates the stopped record and dates the deadline on the next pass,
		// which the missing record no longer refuses (::vmDiskChangeFinding).
		return nil
	}
	if err != nil {
		return err
	}
	if !vmOwnedBy(vm, env) || vmStoredRunning(vm) {
		return nil
	}
	stopRequested := vm.GetAnnotations()[vmStopRequestedAnnotation]
	if stopRequested == "" {
		return nil
	}
	_, _, err = r.reconcileStop(ctx, env, desired, vm, vmi, false, stopRequested, cfg, now)
	return err
}

// forceStopVMI deletes the VMI without a grace period, reporting whether the
// delete was accepted. KubeVirt's graceful path for running=false is an ACPI
// shutdown; this is the fallback when the guest does not honour it. The delete
// is conditioned on the UID of the instance this pass observed: if that
// instance is replaced first, the delete conflicts and the next pass
// re-observes instead of killing the replacement. A NotFound is not an
// accepted delete: the guest went down on its own, and the stop must not be
// recorded as a kill.
func (r *VMEnvironmentReconciler) forceStopVMI(ctx context.Context, observed *unstructured.Unstructured) (bool, error) {
	if observed == nil {
		return false, nil
	}
	// The delete is unconditional once issued, so the instance must be one this
	// environment's VM started. A same-name instance another controller owns is
	// that controller's guest; the name-conflict check reports it, and this
	// guard keeps a race with the check from killing it.
	if !vmInstanceOwned(observed) {
		return false, fmt.Errorf("VirtualMachineInstance %s/%s is not controlled by this environment's VirtualMachine",
			observed.GetNamespace(), observed.GetName())
	}
	uid := observed.GetUID()
	vmi := &unstructured.Unstructured{}
	vmi.SetGroupVersionKind(virtualMachineInstanceGVK)
	vmi.SetNamespace(observed.GetNamespace())
	vmi.SetName(observed.GetName())
	err := r.Delete(ctx, vmi, client.GracePeriodSeconds(0), client.Preconditions{UID: &uid})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// clearVMAnnotations removes the controller-owned annotations from the VM in
// one write. Clearing them one at a time would build the second Update from the
// read the first one superseded, so the API server would reject it.
func (r *VMEnvironmentReconciler) clearVMAnnotations(ctx context.Context, vm *unstructured.Unstructured, keys ...string) error {
	if vm == nil {
		return nil
	}
	annotations := vm.GetAnnotations()
	present := false
	for _, key := range keys {
		if _, ok := annotations[key]; ok {
			present = true
			break
		}
	}
	if !present {
		return nil
	}
	updated := vm.DeepCopy()
	annotations = updated.GetAnnotations()
	for _, key := range keys {
		delete(annotations, key)
	}
	updated.SetAnnotations(annotations)
	return r.Update(ctx, updated)
}

// vmRunningDecision is the running state to write this pass, together with the
// restart and stop clocks the VM carries.
//
// A restart is a stop now and a start once the instance is gone. The processed
// timestamp makes it one-shot: it is recorded only when the start is issued, so
// a crash between the two steps resumes rather than repeating the stop.
func vmRunningDecision(env *aiv1alpha1.VMEnvironment, vm, vmi *unstructured.Unstructured, now time.Time) (running bool, processed, stopRequested string) {
	running = env.Spec.Running
	if vm != nil {
		annotations := vm.GetAnnotations()
		processed = annotations[vmRestartProcessedAnnotation]
		stopRequested = annotations[vmStopRequestedAnnotation]
	}

	restartAt := env.Annotations[vmRestartRequestedAnnotation]
	if env.Spec.Running && restartAt != "" && restartAt != processed {
		if vm != nil {
			storedRunning, _, _ := unstructured.NestedBool(vm.Object, specField, "running")
			if storedRunning {
				running = false
				if stopRequested == "" {
					stopRequested = now.UTC().Format(time.RFC3339)
				}
			} else if vmi == nil {
				running = true
				processed = restartAt
			} else {
				running = false // waiting for the instance to exit
			}
		} else if vmInstanceOwned(vmi) {
			// The record disappeared while the guest it controls survived: the
			// stop half is still in flight. Halt the recreated VM, and let the
			// arm below date the guest's deadline; the restart is spent only
			// once that instance is gone.
			running = false
		} else {
			// Nothing to restart before the VM exists; the request is spent.
			processed = restartAt
		}
	}

	// The stop clock starts when a running guest is first asked to stop
	// (including the stop half of a restart); it bounds the graceful window. A
	// live instance arms it too when the VM record no longer says the guest was
	// running: a record removed mid-stop is recreated from the spec, which
	// carries no such flag, but the instance it left behind still needs a
	// deadline. Only an instance this environment's own VM started counts; one
	// merely sharing the name would otherwise be killed by a stop meant for
	// another environment's guest. The apply below persists the clock on that
	// record.
	if !running && stopRequested == "" {
		if vmInstanceOwned(vmi) {
			stopRequested = now.UTC().Format(time.RFC3339)
		} else if vmi == nil && vm != nil {
			storedRunning, _, _ := unstructured.NestedBool(vm.Object, "spec", "running")
			if storedRunning {
				stopRequested = now.UTC().Format(time.RFC3339)
			}
		}
	}
	// A guest that is meant to run has no stop in flight. Clearing the clock
	// here is what keeps a stale one from timing out the next stop the instant
	// it is requested.
	if running {
		stopRequested = ""
	}
	return running, processed, stopRequested
}

// vmOwnedBy reports whether obj is controlled by the environment's controller
// reference.
func vmOwnedBy(obj client.Object, env *aiv1alpha1.VMEnvironment) bool {
	owner := metav1.GetControllerOf(obj)
	return owner != nil && owner.UID == env.UID
}

// vmInstanceOwned reports whether the instance carrying the environment's name
// was started by the VirtualMachine KubeVirt gives that name: an instance is
// created with a controller owner reference to its VM, and the VM is the
// environment's own. The reference's UID is not compared: a record deleted and
// recreated under the same name still owns the guest it left running, and that
// guest is the one a stop must finish.
func vmInstanceOwned(vmi *unstructured.Unstructured) bool {
	if vmi == nil {
		return false
	}
	owner := metav1.GetControllerOf(vmi)
	return owner != nil && owner.Kind == virtualMachineGVK.Kind && owner.Name == vmi.GetName()
}

// vmInstanceOwnedByEnvironment is the ownership check for a stop or a kill:
// stricter than ::vmInstanceOwned, because deletion bypasses the spec gate and
// an unconditional delete would be irreversible. The instance's controller must
// be the VirtualMachine carrying the environment's name, and that VM must be
// the environment's own — a same-name VM another workload controls does not
// make its instance this environment's. For the record-less case, the
// environment label KubeVirt copies from the VM template is the evidence that
// remains: an instance without it is foreign.
//
// The owner UID is compared only as evidence of the same incarnation. A guest
// outliving a deleted and recreated record still carries the label this
// environment wrote, and that is the one case a stop must still finish.
func vmInstanceOwnedByEnvironment(vmi, vm *unstructured.Unstructured, env *aiv1alpha1.VMEnvironment) bool {
	if vmi == nil {
		return false
	}
	owner := metav1.GetControllerOf(vmi)
	if owner == nil || owner.Kind != virtualMachineGVK.Kind || owner.Name != env.Name {
		return false
	}
	labelled := vmi.GetLabels()[vmEnvironmentLabelKey] == env.Name
	if vm == nil {
		return labelled
	}
	if !vmOwnedBy(vm, env) {
		return false
	}
	return owner.UID == vm.GetUID() || labelled
}

// SetupWithManager registers the environment controller. Kinds whose CRDs may
// be absent are watched only when the cluster serves them; a missing kind never
// fails manager startup.
func (r *VMEnvironmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	cfg := r.Config.defaulted()
	if cfg.GatewayName == "" {
		return fmt.Errorf("the gateway name is required for publishing VM SSH endpoints")
	}
	if cfg.L4PortRangeStart < 1 || cfg.L4PortRangeEnd > 65535 || cfg.L4PortRangeStart > cfg.L4PortRangeEnd {
		return fmt.Errorf("the L4 port range %d-%d is not a usable range", cfg.L4PortRangeStart, cfg.L4PortRangeEnd)
	}
	if err := validateVMRoCEConfig(cfg); err != nil {
		return err
	}
	if err := validateVMGPUConfig(cfg); err != nil {
		return err
	}
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder(vmManagedByValue)
	}
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if r.RESTMapper == nil {
		r.RESTMapper = mgr.GetRESTMapper()
	}
	if r.ports == nil {
		r.ports = sharedPortAllocator
	}

	builder := ctrl.NewControllerManagedBy(mgr).
		For(&aiv1alpha1.VMEnvironment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.enqueueForVMEnvironmentSecret)).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(r.enqueueForVMDataplaneService)).
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(vmEnqueueForDataDiskClaim)).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(r.enqueueForVMConsoleProxy)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.enqueueVMEnvironmentsForNode),
			ctrlbuilder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					oldNode, okOld := e.ObjectOld.(*corev1.Node)
					newNode, okNew := e.ObjectNew.(*corev1.Node)
					return okOld && okNew && vmGPUNodeChanged(oldNode, newNode)
				},
			})).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.enqueueForVMPod))
	if dataVolumeKindServed(mgr.GetRESTMapper()) {
		builder = builder.Watches(newDataVolumeObject(),
			handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &aiv1alpha1.VMEnvironment{}, handler.OnlyControllerOwner()))
	}
	if virtualMachineKindServed(mgr.GetRESTMapper()) {
		builder = builder.Watches(newVirtualMachineObject(),
			handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &aiv1alpha1.VMEnvironment{}, handler.OnlyControllerOwner()))
	}
	if virtualMachineInstanceKindServed(mgr.GetRESTMapper()) {
		builder = builder.Watches(newVMIObject(), handler.EnqueueRequestsFromMapFunc(vmEnqueueForInstance))
	}
	if virtualMachineInstanceMigrationKindServed(mgr.GetRESTMapper()) {
		builder = builder.Watches(newVMIMigrationObject(), handler.EnqueueRequestsFromMapFunc(vmEnqueueForInstance))
	}
	if ipClaimKindServed(mgr.GetRESTMapper()) {
		// Owns: the claim is this environment's own child, and what it reports is
		// this environment's input — the address, and the NAD the address lives
		// in. Without the watch the address would only ever be noticed at the
		// next poll, and the environment would render its interfaces late.
		builder = builder.Owns(&ipamv1alpha1.IPClaim{})
	}
	watches := []struct {
		kind string
		add  func()
	}{
		{gatewayKind, func() {
			builder.Watches(&gatewayv1.Gateway{}, handler.EnqueueRequestsFromMapFunc(r.enqueueAllVMEnvironments))
		}},
		{listenerSetKind, func() {
			// Owns follows this environment's own listener; Watches catches the
			// other kind's entries, whose release frees a port this one may take.
			builder = builder.Owns(&gatewayv1.ListenerSet{}).
				Watches(&gatewayv1.ListenerSet{}, handler.EnqueueRequestsFromMapFunc(r.enqueueForVMPortRelease))
		}},
		{tcpRouteKind, func() {
			builder = builder.Owns(&gatewayv1.TCPRoute{}).
				Watches(&gatewayv1.TCPRoute{}, handler.EnqueueRequestsFromMapFunc(r.enqueueForVMPortRelease))
		}},
		{udpRouteKind, func() {
			builder = builder.Owns(&gatewayv1.UDPRoute{})
		}},
		{httpRouteKind, func() {
			// The console route lives in the proxy's namespace, so it cannot be an
			// Owns watch; its labels carry the environment's identity instead.
			builder.Watches(&gatewayv1.HTTPRoute{}, handler.EnqueueRequestsFromMapFunc(r.enqueueForVMHTTPRoute))
		}},
	}
	for _, watch := range watches {
		installed, err := gatewayAPICRDInstalled(mgr, watch.kind)
		if err != nil {
			return fmt.Errorf("probing whether the %s kind is served: %w", watch.kind, err)
		}
		if installed {
			watch.add()
		}
	}
	return builder.Complete(r)
}

// vmEnqueueForLauncherPod maps a virt-launcher pod back to its environment. The
// pod's controller reference points at the VMI, which this controller names
// after the environment, so the reference is followed without a read.
func vmEnqueueForLauncherPod(_ context.Context, obj client.Object) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok || pod.Labels[virtLauncherLabel] != virtLauncherLabelValue {
		return nil
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != virtualMachineInstanceGVK.Kind {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: pod.Namespace, Name: owner.Name}}}
}

// vmEnqueueForDataDiskClaim maps a data disk's claim to its environment, so a
// claim that binds or finishes expanding is seen at once rather than at the
// next poll. The role label keeps out claims this controller does not manage:
// the system disk's claim is watched through its DataVolume. A retained claim
// carries the environment label even though it has no owner reference, which is
// why this is a mapping watch rather than ::Owns.
func vmEnqueueForDataDiskClaim(_ context.Context, obj client.Object) []reconcile.Request {
	if obj.GetLabels()[vmDiskRoleLabelKey] != vmDataDiskRoleValue {
		return nil
	}
	envName := obj.GetLabels()[vmEnvironmentLabelKey]
	if envName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: obj.GetNamespace(), Name: envName}}}
}

// enqueueForVMEnvironmentSecret maps a Secret to the environments that name it
// as a credential source (spec.ssh.authorizedKeysSecret or
// spec.ssh.passwordAuth.passwordSecret), so creating or fixing it is seen at
// once rather than at the next poll. The references are same-namespace, so
// Secrets elsewhere short-circuit cheaply. The platform's own credential
// Secrets need no mapping: they are owned by their environment, and ::Owns
// covers them.
func (r *VMEnvironmentReconciler) enqueueForVMEnvironmentSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	secret := obj.(*corev1.Secret)
	list := &aiv1alpha1.VMEnvironmentList{}
	if err := r.List(ctx, list, client.InNamespace(secret.Namespace)); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0)
	for i := range list.Items {
		env := &list.Items[i]
		if !vmReferencesSecret(env, secret.Name) {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: env.Namespace, Name: env.Name}})
	}
	return reqs
}

// vmReferencesSecret reports whether the environment's spec names this Secret
// as a credential source.
func vmReferencesSecret(env *aiv1alpha1.VMEnvironment, name string) bool {
	if env.Spec.SSH == nil {
		return false
	}
	if env.Spec.SSH.AuthorizedKeysSecret != nil && env.Spec.SSH.AuthorizedKeysSecret.Name == name {
		return true
	}
	password := env.Spec.SSH.PasswordAuth
	return password != nil && password.PasswordSecret != nil && password.PasswordSecret.Name == name
}

// enqueueForVMDataplaneService maps the Gateway's dataplane Service to every
// VM environment. The Service is owned by Envoy Gateway, so the owner-based
// Service watch passes it over, and it is what says which port each listener is
// reachable on (see externalPorts): a dataplane recreated with different
// nodePorts renumbers every listener without touching the environment's own
// objects.
func (r *VMEnvironmentReconciler) enqueueForVMDataplaneService(ctx context.Context, obj client.Object) []reconcile.Request {
	cfg := r.Config.defaulted()
	if cfg.GatewayDataplaneNamespace == "" || obj.GetNamespace() != cfg.GatewayDataplaneNamespace {
		return nil
	}
	labels := obj.GetLabels()
	if labels[gatewayDataplaneNameLabel] != cfg.GatewayName ||
		labels[gatewayDataplaneNamespaceLabel] != cfg.GatewayNamespace {
		return nil
	}
	return r.enqueueAllVMEnvironments(ctx, obj)
}

func newVirtualMachineObject() *unstructured.Unstructured {
	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(virtualMachineGVK)
	return vm
}

func newVMIObject() *unstructured.Unstructured {
	vmi := &unstructured.Unstructured{}
	vmi.SetGroupVersionKind(virtualMachineInstanceGVK)
	return vmi
}
