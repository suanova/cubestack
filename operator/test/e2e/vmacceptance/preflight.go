package vmacceptance

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	defaultGatewayNamespace = "envoy-gateway-system"
	defaultHTTPPort         = 80
	defaultDiskStorageClass = "ceph-rbd-ephemeral"
	defaultRoCEResource     = "mellanox.com/roce_vf"
	defaultGPULabel         = "metax-tech.com/gpu.product"
	defaultConsoleProxyEnv  = "cubestack-system"
	consoleProxyName        = "cubestack-vm-console-proxy"
	gpuDeviceResource       = "metax-tech.com/vfio-gpu"
	rocePoolLabel           = "ai.cubestack.io/roce-pool"
)

var (
	vmGVK           = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"}
	vmiGVK          = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance"}
	kubeVirtListGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "KubeVirtList"}
)

// Result is one precondition's outcome.
type Result struct {
	Name   string
	Detail string
	Err    error
}

// Ok reports whether the precondition held.
func (r Result) Ok() bool { return r.Err == nil }

// String renders the result the way the run prints it.
func (r Result) String() string {
	if r.Ok() {
		return fmt.Sprintf("PASS  %-28s %s", r.Name, r.Detail)
	}
	return fmt.Sprintf("FAIL  %-28s %v", r.Name, r.Err)
}

// Cluster is what the preflight established about the cluster under test.
type Cluster struct {
	ManagerNamespace string
	ManagerName      string

	GatewayNamespace string
	GatewayName      string
	GatewayAddress   string
	HTTPPort         int32

	DiskStorageClass string
	BootTimeout      time.Duration

	KubeVirtVersion string

	VMImageName  string
	VMImage      *aiv1alpha1.VMImage
	NodeCount    int
	GPUCapacity  int64
	RoCECapacity int64
	GPULabel     string
	RoCEResource string
	RoCENetwork  string
	RoCEPool     string

	UnderlayPool string

	ConsoleProxyNamespace string
}

// Preflight checks every VMEnvironment acceptance precondition and returns the
// cluster description it built.
type Preflight struct {
	Client client.Client
	Dialer Dialer

	AllowKind         bool
	Namespace         string
	PlatformNamespace string
	ImageName         string
	UnderlayPool      string
	RoCEPool          string
}

// Run performs every check. The description is returned even when checks
// failed, because the failure messages are built from it.
func (p Preflight) Run(ctx context.Context) (Cluster, []Result) {
	var c Cluster
	var results []Result
	add := func(r Result) { results = append(results, r) }

	add(p.checkContext())
	add(p.checkManager(ctx, &c))
	add(p.checkCRDs(ctx))
	add(p.checkKubeVirt(ctx, &c))
	add(p.checkGateway(ctx, &c))
	add(p.checkAllowedListeners(ctx, &c))
	add(p.checkVMImage(ctx, &c))
	add(p.checkStorage(ctx, &c))
	add(p.checkNodes(ctx, &c))
	add(p.checkConsoleProxy(ctx, &c))
	add(p.checkUnderlayPool(ctx, &c))
	add(p.checkRoCEPool(ctx, &c))
	if c.GatewayAddress != "" {
		add(p.checkReach(ctx, &c))
	}
	return c, results
}

func (p Preflight) checkContext() Result {
	const name = "cluster identity"
	current, err := CurrentContext()
	if err != nil {
		return Result{Name: name, Err: err}
	}
	if strings.HasPrefix(current, "kind-") {
		if p.AllowKind {
			return Result{Name: name, Detail: "context " + current + " (kind, allowed by VM_E2E_ALLOW_KIND)"}
		}
		return Result{
			Name: name,
			Err: fmt.Errorf("context %q is a kind cluster; this suite runs against an existing "+
				"cluster (set VM_E2E_ALLOW_KIND=1 only to admit a kind cluster built for this run)", current),
		}
	}
	return Result{Name: name, Detail: "context " + current}
}

func (p Preflight) checkManager(ctx context.Context, c *Cluster) Result {
	const name = "manager"
	var deploys appsv1.DeploymentList
	if err := p.Client.List(ctx, &deploys); err != nil {
		return Result{Name: name, Err: fmt.Errorf("listing Deployments: %w", err)}
	}
	for i := range deploys.Items {
		d := &deploys.Items[i]
		for _, container := range d.Spec.Template.Spec.Containers {
			args := flagMap(container.Args)
			if _, ok := args["gateway-name"]; !ok {
				continue
			}
			c.ManagerNamespace, c.ManagerName = d.Namespace, d.Name
			c.GatewayName = args["gateway-name"]
			c.GatewayNamespace = args["gateway-namespace"]
			if c.GatewayNamespace == "" {
				c.GatewayNamespace = defaultGatewayNamespace
			}
			c.DiskStorageClass = args["vm-disk-storage-class"]
			if c.DiskStorageClass == "" {
				c.DiskStorageClass = defaultDiskStorageClass
			}
			c.BootTimeout = defaultBootTimeout
			if v, err := time.ParseDuration(args["vm-boot-timeout"]); err == nil && v > 0 {
				c.BootTimeout = v
			}
			c.RoCEResource = args["vm-roce-resource"]
			if c.RoCEResource == "" {
				c.RoCEResource = defaultRoCEResource
			}
			c.RoCENetwork = args["vm-roce-nad"]
			if c.RoCENetwork == "" {
				c.RoCENetwork = "cubestack-system/vm-roce-network"
			}
			c.GPULabel = args["vm-gpu-model-label"]
			if c.GPULabel == "" {
				c.GPULabel = defaultGPULabel
			}
			c.ConsoleProxyNamespace = args["console-proxy-namespace"]
			if c.ConsoleProxyNamespace == "" {
				c.ConsoleProxyNamespace = defaultConsoleProxyEnv
			}
			return Result{
				Name: name,
				Detail: fmt.Sprintf("%s/%s → gateway %s/%s, storage %s, boot timeout %s",
					d.Namespace, d.Name, c.GatewayNamespace, c.GatewayName, c.DiskStorageClass, c.BootTimeout),
			}
		}
	}
	return Result{
		Name: name,
		Err:  fmt.Errorf("no Deployment carries --gateway-name; the controller manager is not running"),
	}
}

func (p Preflight) checkCRDs(ctx context.Context) Result {
	const name = "CRDs"
	required := []string{
		"vmenvironments.ai.cubestack.io",
		"vmimages.ai.cubestack.io",
		"ippools.ipam.cubestack.io",
		"ipclaims.ipam.cubestack.io",
		"virtualmachines.kubevirt.io",
		"virtualmachineinstances.kubevirt.io",
		"virtualmachineinstancemigrations.kubevirt.io",
		"datavolumes.cdi.kubevirt.io",
		"listenersets.gateway.networking.k8s.io",
		"tcproutes.gateway.networking.k8s.io",
		"httproutes.gateway.networking.k8s.io",
	}
	var crds apiextensionsv1.CustomResourceDefinitionList
	if err := p.Client.List(ctx, &crds); err != nil {
		return Result{Name: name, Err: fmt.Errorf("listing CRDs: %w", err)}
	}
	have := map[string]bool{}
	for i := range crds.Items {
		have[crds.Items[i].Name] = true
	}
	var missing []string
	for _, r := range required {
		if !have[r] {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		return Result{Name: name, Err: fmt.Errorf("missing CRDs: %s", strings.Join(missing, ", "))}
	}
	return Result{Name: name, Detail: fmt.Sprintf("%d required CRDs installed", len(required))}
}

func (p Preflight) checkKubeVirt(ctx context.Context, c *Cluster) Result {
	const name = "KubeVirt"
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(kubeVirtListGVK)
	if err := p.Client.List(ctx, list); err != nil {
		return Result{Name: name, Err: fmt.Errorf("listing KubeVirt installations: %w", err)}
	}
	for i := range list.Items {
		kv := &list.Items[i]
		phase, _, _ := unstructured.NestedString(kv.Object, "status", "phase")
		if phase != "Deployed" {
			continue
		}
		c.KubeVirtVersion = kv.GetName()
		if v, ok, _ := unstructured.NestedString(kv.Object, "status", "observedKubeVirtVersion"); ok && v != "" {
			c.KubeVirtVersion = v
		}
		return Result{Name: name, Detail: fmt.Sprintf("%s/%s Deployed (%s)",
			kv.GetNamespace(), kv.GetName(), c.KubeVirtVersion)}
	}
	if len(list.Items) == 0 {
		return Result{Name: name, Err: fmt.Errorf("no KubeVirt resource found")}
	}
	return Result{Name: name, Err: fmt.Errorf("KubeVirt is installed but not Deployed")}
}

func (p Preflight) checkGateway(ctx context.Context, c *Cluster) Result {
	const name = "Gateway"
	if c.GatewayName == "" {
		return Result{Name: name, Err: fmt.Errorf("not reached: manager gave no --gateway-name")}
	}
	var gw gatewayv1.Gateway
	key := client.ObjectKey{Namespace: c.GatewayNamespace, Name: c.GatewayName}
	if err := p.Client.Get(ctx, key, &gw); err != nil {
		return Result{Name: name, Err: fmt.Errorf("reading %s/%s: %w", c.GatewayNamespace, c.GatewayName, err)}
	}
	for _, t := range []gatewayv1.GatewayConditionType{
		gatewayv1.GatewayConditionAccepted,
		gatewayv1.GatewayConditionProgrammed,
	} {
		cond := meta.FindStatusCondition(gw.Status.Conditions, string(t))
		if cond == nil || cond.Status != metav1.ConditionTrue {
			return Result{Name: name, Err: fmt.Errorf("%s/%s %s is not True", c.GatewayNamespace, c.GatewayName, t)}
		}
	}
	if len(gw.Status.Addresses) == 0 || gw.Status.Addresses[0].Value == "" {
		return Result{Name: name, Err: fmt.Errorf("%s/%s has no assigned address", c.GatewayNamespace, c.GatewayName)}
	}
	c.GatewayAddress = gw.Status.Addresses[0].Value
	c.HTTPPort = defaultHTTPPort
	for _, l := range gw.Spec.Listeners {
		if l.Name == "http" {
			c.HTTPPort = int32(l.Port)
		}
	}
	return Result{Name: name, Detail: fmt.Sprintf("%s/%s address=%s http=%d",
		c.GatewayNamespace, c.GatewayName, c.GatewayAddress, c.HTTPPort)}
}

func (p Preflight) checkAllowedListeners(ctx context.Context, c *Cluster) Result {
	const name = "allowedListeners"
	if c.GatewayName == "" {
		return Result{Name: name, Err: fmt.Errorf("not reached: no Gateway")}
	}
	var gw gatewayv1.Gateway
	key := client.ObjectKey{Namespace: c.GatewayNamespace, Name: c.GatewayName}
	if err := p.Client.Get(ctx, key, &gw); err != nil {
		return Result{Name: name, Err: fmt.Errorf("reading %s/%s: %w", c.GatewayNamespace, c.GatewayName, err)}
	}
	if gw.Spec.AllowedListeners == nil || gw.Spec.AllowedListeners.Namespaces == nil {
		return Result{Name: name, Err: fmt.Errorf(
			"%s/%s sets no allowedListeners; the API default is None, which refuses every ListenerSet, "+
				"so no ssh or L4 application port is ever programmed", c.GatewayNamespace, c.GatewayName)}
	}
	from := gw.Spec.AllowedListeners.Namespaces.From
	if from == nil || *from != gatewayv1.NamespacesFromAll {
		got := "<unset>"
		if from != nil {
			got = string(*from)
		}
		return Result{Name: name, Err: fmt.Errorf("%s/%s allowedListeners.namespaces.from=%s, expected All",
			c.GatewayNamespace, c.GatewayName, got)}
	}
	return Result{Name: name, Detail: "from: All"}
}

func (p Preflight) checkVMImage(ctx context.Context, c *Cluster) Result {
	const name = "VMImage"
	if p.ImageName == "" {
		return Result{Name: name, Err: fmt.Errorf("VM_E2E_IMAGE is not set; name a ready VMImage to boot")}
	}
	var img aiv1alpha1.VMImage
	if err := p.Client.Get(ctx, client.ObjectKey{Name: p.ImageName}, &img); err != nil {
		return Result{Name: name, Err: fmt.Errorf("reading VMImage %q: %w", p.ImageName, err)}
	}
	ready := meta.FindStatusCondition(img.Status.Conditions, string(aiv1alpha1.ConditionReady))
	if ready == nil || ready.Status != metav1.ConditionTrue {
		reason := "<none>"
		if ready != nil {
			reason = ready.Reason
		}
		return Result{Name: name, Err: fmt.Errorf("VMImage %q is not Ready (reason %s)", p.ImageName, reason)}
	}
	if img.Spec.Deprecated {
		return Result{Name: name, Err: fmt.Errorf("VMImage %q is deprecated; use a current catalogue entry", p.ImageName)}
	}
	c.VMImageName = p.ImageName
	c.VMImage = &img
	return Result{Name: name, Detail: fmt.Sprintf("%s (%s %s/%s, min disk %s, guest agent %t, datavolume %s)",
		img.Name, img.Spec.OS, img.Spec.OSVersion, img.Spec.Architecture,
		img.Spec.MinSystemDisk.String(), img.Spec.GuestAgent, img.Status.DataVolume)}
}

func (p Preflight) checkStorage(ctx context.Context, c *Cluster) Result {
	const name = "disk StorageClass"
	class := c.DiskStorageClass
	if class == "" {
		class = defaultDiskStorageClass
	}
	var sc storagev1.StorageClass
	if err := p.Client.Get(ctx, client.ObjectKey{Name: class}, &sc); err != nil {
		return Result{Name: name, Err: fmt.Errorf("StorageClass %s: %v; environments' system disks are cloned onto it", class, err)}
	}
	return Result{Name: name, Detail: fmt.Sprintf("%s (%s)", class, sc.Provisioner)}
}

func (p Preflight) checkNodes(ctx context.Context, c *Cluster) Result {
	const name = "nodes"
	var nodes corev1.NodeList
	if err := p.Client.List(ctx, &nodes); err != nil {
		return Result{Name: name, Err: fmt.Errorf("listing Nodes: %w", err)}
	}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if !isReadySchedulableNode(n) {
			continue
		}
		c.NodeCount++
		if q, ok := n.Status.Allocatable[corev1.ResourceName(gpuDeviceResource)]; ok {
			c.GPUCapacity += q.Value()
		}
		if c.RoCEResource != "" {
			if q, ok := n.Status.Allocatable[corev1.ResourceName(c.RoCEResource)]; ok {
				c.RoCECapacity += q.Value()
			}
		}
	}
	if c.NodeCount == 0 {
		return Result{Name: name, Err: fmt.Errorf("no Ready, schedulable nodes")}
	}
	return Result{Name: name, Detail: fmt.Sprintf("%d ready nodes, %s=%d, %s=%d",
		c.NodeCount, gpuDeviceResource, c.GPUCapacity, c.RoCEResource, c.RoCECapacity)}
}

func isReadySchedulableNode(n *corev1.Node) bool {
	if n.Spec.Unschedulable {
		return false
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func (p Preflight) checkConsoleProxy(ctx context.Context, c *Cluster) Result {
	const name = "console proxy"
	ns := c.ConsoleProxyNamespace
	if ns == "" {
		ns = defaultConsoleProxyEnv
	}
	var d appsv1.Deployment
	if err := p.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: consoleProxyName}, &d); err != nil {
		return Result{Name: name, Err: fmt.Errorf("console proxy Deployment %s/%s: %w", ns, consoleProxyName, err)}
	}
	if d.Spec.Replicas != nil && *d.Spec.Replicas == 0 {
		return Result{Name: name, Err: fmt.Errorf("%s/%s is scaled to zero", ns, consoleProxyName)}
	}
	avail := deploymentCondition(&d, appsv1.DeploymentAvailable)
	if avail == nil || avail.Status != corev1.ConditionTrue || d.Status.AvailableReplicas < 1 {
		return Result{Name: name, Err: fmt.Errorf("%s/%s has no available replica", ns, consoleProxyName)}
	}
	return Result{Name: name, Detail: fmt.Sprintf("%s/%s available=%d", ns, consoleProxyName, d.Status.AvailableReplicas)}
}

func (p Preflight) checkUnderlayPool(ctx context.Context, c *Cluster) Result {
	const name = "underlay pool"
	if p.UnderlayPool == "" {
		return Result{Name: name, Detail: "VM_E2E_UNDERLAY_POOL unset (underlay specs skipped)"}
	}
	var pool ipamv1alpha1.IPPool
	if err := p.Client.Get(ctx, client.ObjectKey{Name: p.UnderlayPool}, &pool); err != nil {
		return Result{Name: name, Err: fmt.Errorf("reading IPPool %q: %w", p.UnderlayPool, err)}
	}
	if !slices.Contains(pool.Spec.Namespaces, p.Namespace) {
		return Result{Name: name, Err: fmt.Errorf("IPPool %q does not list namespace %q in spec.namespaces %v; "+
			"claims in the run namespace will report NamespaceNotAllowed", p.UnderlayPool, p.Namespace, pool.Spec.Namespaces)}
	}
	if cond := meta.FindStatusCondition(pool.Status.Conditions, string(ipamv1alpha1.ConditionAvailable)); cond != nil && cond.Status == metav1.ConditionFalse {
		return Result{Name: name, Err: fmt.Errorf("IPPool %q Available=False (%s: %s)", p.UnderlayPool, cond.Reason, cond.Message)}
	}
	c.UnderlayPool = p.UnderlayPool
	return Result{Name: name, Detail: fmt.Sprintf("%s range %s-%s", pool.Name, pool.Spec.Range.Start, pool.Spec.Range.End)}
}

func (p Preflight) checkRoCEPool(ctx context.Context, c *Cluster) Result {
	const name = "RoCE pool"
	if p.RoCEPool != "" {
		var pool ipamv1alpha1.IPPool
		if err := p.Client.Get(ctx, client.ObjectKey{Name: p.RoCEPool}, &pool); err != nil {
			return Result{Name: name, Err: fmt.Errorf("reading IPPool %q: %w", p.RoCEPool, err)}
		}
		c.RoCEPool = p.RoCEPool
		return Result{Name: name, Detail: pool.Name}
	}
	var pools ipamv1alpha1.IPPoolList
	if err := p.Client.List(ctx, &pools, client.MatchingLabels{rocePoolLabel: "true"}); err != nil {
		return Result{Name: name, Err: fmt.Errorf("listing RoCE IPPools: %w", err)}
	}
	var usable []string
	for i := range pools.Items {
		if slices.Contains(pools.Items[i].Spec.Namespaces, p.Namespace) {
			usable = append(usable, pools.Items[i].Name)
		}
	}
	switch len(usable) {
	case 0:
		return Result{Name: name, Detail: fmt.Sprintf("no %s=true pool lists namespace %s (RoCE specs skipped)", rocePoolLabel, p.Namespace)}
	case 1:
		c.RoCEPool = usable[0]
		return Result{Name: name, Detail: usable[0]}
	default:
		return Result{Name: name, Err: fmt.Errorf("more than one %s=true IPPool lists namespace %s (%s); "+
			"set VM_E2E_RDMA_POOL to choose one", rocePoolLabel, p.Namespace, strings.Join(usable, ", "))}
	}
}

func (p Preflight) checkReach(ctx context.Context, c *Cluster) Result {
	const name = "reach"
	addr := net.JoinHostPort(c.GatewayAddress, strconv.Itoa(int(c.HTTPPort)))
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := p.Dialer.DialContext(probeCtx, "tcp", addr)
	if err != nil {
		via := "directly"
		if p.Dialer.Proxy != "" {
			via = "through " + p.Dialer.Proxy
		}
		return Result{Name: name, Err: fmt.Errorf("cannot reach %s %s: %v; on a private network start a proxy "+
			"and set VM_E2E_PROXY, e.g. ssh -D 1080 <node> then VM_E2E_PROXY=socks5h://127.0.0.1:1080", addr, via, err)}
	}
	_ = conn.Close()
	via := "direct"
	if p.Dialer.Proxy != "" {
		via = p.Dialer.Proxy
	}
	return Result{Name: name, Detail: fmt.Sprintf("%s via %s", addr, via)}
}

func deploymentCondition(d *appsv1.Deployment, t appsv1.DeploymentConditionType) *appsv1.DeploymentCondition {
	for i := range d.Status.Conditions {
		if d.Status.Conditions[i].Type == t {
			return &d.Status.Conditions[i]
		}
	}
	return nil
}

func flagMap(args []string) map[string]string {
	m := make(map[string]string, len(args))
	for _, a := range args {
		name, value, _ := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		m[name] = value
	}
	return m
}
