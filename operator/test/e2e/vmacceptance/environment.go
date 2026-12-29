package vmacceptance

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	pollInterval = 2 * time.Second
)

// Environment is one VMEnvironment and the assertions' handle on it.
type Environment struct {
	Suite     *Suite
	Name      string
	Namespace string
	obj       *aiv1alpha1.VMEnvironment
}

// Manifest builds the default VMEnvironment for this run, before Create.
func (s *Suite) Manifest(name string, mutate func(*aiv1alpha1.VMEnvironment)) *aiv1alpha1.VMEnvironment {
	env := &aiv1alpha1.VMEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace},
		Spec: aiv1alpha1.VMEnvironmentSpec{
			Image:   s.ImageName,
			Running: true,
			Resources: aiv1alpha1.ResourcesSpec{
				CPU:    s.CPU,
				Memory: s.Memory,
			},
			SystemDisk: aiv1alpha1.VMSystemDisk{Size: s.SystemDiskSize()},
		},
	}
	if mutate != nil {
		mutate(env)
	}
	return env
}

// Create creates an environment in the run namespace and returns its handle.
func (s *Suite) Create(ctx context.Context, name string, mutate func(*aiv1alpha1.VMEnvironment)) (*Environment, error) {
	return s.CreateIn(ctx, s.Namespace, name, mutate)
}

// CreateIn creates an environment in a named namespace.
func (s *Suite) CreateIn(ctx context.Context, namespace, name string, mutate func(*aiv1alpha1.VMEnvironment)) (*Environment, error) {
	env := s.Manifest(name, mutate)
	env.Namespace = namespace
	if err := s.Client.Create(ctx, env); err != nil {
		return nil, fmt.Errorf("creating VMEnvironment %s/%s: %w", namespace, name, err)
	}
	return &Environment{Suite: s, Name: name, Namespace: namespace, obj: env}, nil
}

// Refresh reads the environment's current state into the handle.
func (e *Environment) Refresh(ctx context.Context) error {
	got := &aiv1alpha1.VMEnvironment{}
	if err := e.Suite.Client.Get(ctx, types.NamespacedName{Namespace: e.Namespace, Name: e.Name}, got); err != nil {
		return fmt.Errorf("reading VMEnvironment %s/%s: %w", e.Namespace, e.Name, err)
	}
	e.obj = got
	return nil
}

// Object returns the last read copy of the environment.
func (e *Environment) Object() *aiv1alpha1.VMEnvironment { return e.obj }

// Update applies mutate to a fresh copy and updates it, retrying conflicts.
func (e *Environment) Update(ctx context.Context, mutate func(*aiv1alpha1.VMEnvironment)) error {
	var lastErr error
	for range 5 {
		fresh := &aiv1alpha1.VMEnvironment{}
		if err := e.Suite.Client.Get(ctx, types.NamespacedName{Namespace: e.Namespace, Name: e.Name}, fresh); err != nil {
			return fmt.Errorf("reading VMEnvironment %s/%s: %w", e.Namespace, e.Name, err)
		}
		mutate(fresh)
		err := e.Suite.Client.Update(ctx, fresh)
		if err == nil {
			e.obj = fresh
			return nil
		}
		if !apierrors.IsConflict(err) {
			return fmt.Errorf("updating VMEnvironment %s/%s: %w", e.Namespace, e.Name, err)
		}
		lastErr = err
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("updating VMEnvironment %s/%s: %w", e.Namespace, e.Name, lastErr)
}

// Condition returns the named condition from the last read status.
func (e *Environment) Condition(t aiv1alpha1.ConditionType) *metav1.Condition {
	return apimeta.FindStatusCondition(e.obj.Status.Conditions, string(t))
}

// Endpoint returns the named status endpoint.
func (e *Environment) Endpoint(name string) (aiv1alpha1.Endpoint, bool) {
	for _, ep := range e.obj.Status.Endpoints {
		if ep.Name == name {
			return ep, true
		}
	}
	return aiv1alpha1.Endpoint{}, false
}

// EndpointNames returns the status endpoint names.
func (e *Environment) EndpointNames() []string {
	names := make([]string, 0, len(e.obj.Status.Endpoints))
	for _, ep := range e.obj.Status.Endpoints {
		names = append(names, ep.Name)
	}
	return names
}

// Phase returns the current phase name.
func (e *Environment) Phase() aiv1alpha1.VMPhaseName {
	if e.obj.Status.Phase == nil {
		return ""
	}
	return e.obj.Status.Phase.Name
}

// Summary renders the status in one line for logs and evidence.
func (e *Environment) Summary() string {
	o := e.obj
	phase := "<nil>"
	reason := ""
	if o.Status.Phase != nil {
		phase = string(o.Status.Phase.Name)
		reason = o.Status.Phase.Reason
	}
	conds := make([]string, 0, len(o.Status.Conditions))
	for _, c := range o.Status.Conditions {
		conds = append(conds, fmt.Sprintf("%s=%s(%s)", c.Type, c.Status, c.Reason))
	}
	disks := ""
	if o.Status.SystemDisk != nil {
		disks = fmt.Sprintf("systemDisk=%s", o.Status.SystemDisk.Phase)
		if o.Status.SystemDisk.ImportProgress != nil {
			disks += fmt.Sprintf("(%d%%)", *o.Status.SystemDisk.ImportProgress)
		}
	}
	return fmt.Sprintf("phase=%s reason=%s message=%q node=%q ip=%q %s endpoints=%v conditions=[%s]",
		phase, reason, func() string {
			if o.Status.Phase != nil {
				return o.Status.Phase.Message
			}
			return ""
		}(), o.Status.Node, o.Status.IP, disks, e.EndpointNames(), strings.Join(conds, ", "))
}

// WaitUntil polls until pred is true or the timeout expires. The error names
// what was awaited and carries the last status.
func (e *Environment) WaitUntil(ctx context.Context, timeout time.Duration, what string, pred func(*aiv1alpha1.VMEnvironment) bool) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if err := e.Refresh(ctx); err != nil {
			lastErr = err
		} else if pred(e.obj) {
			return nil
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return fmt.Errorf("timed out waiting for %s on %s/%s: %w", what, e.Namespace, e.Name, lastErr)
			}
			return fmt.Errorf("timed out waiting for %s on %s/%s; last status: %s", what, e.Namespace, e.Name, e.Summary())
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s on %s/%s: %w", what, e.Namespace, e.Name, ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// WaitReady waits until the environment is Running and Ready=True.
func (e *Environment) WaitReady(ctx context.Context) error {
	return e.WaitReadyWithin(ctx, e.Suite.UpTimeout)
}

// WaitReadyWithin waits up to timeout for Running with Ready=True.
func (e *Environment) WaitReadyWithin(ctx context.Context, timeout time.Duration) error {
	return e.WaitUntil(ctx, timeout, "Running and Ready=True", func(env *aiv1alpha1.VMEnvironment) bool {
		if env.Status.Phase == nil || env.Status.Phase.Name != aiv1alpha1.VMPhaseRunning {
			return false
		}
		ready := apimeta.FindStatusCondition(env.Status.Conditions, string(aiv1alpha1.ConditionReady))
		return ready != nil && ready.Status == metav1.ConditionTrue && len(env.Status.Endpoints) > 0
	})
}

// WaitStopped waits until the environment is Stopped with no endpoints.
func (e *Environment) WaitStopped(ctx context.Context) error {
	return e.WaitUntil(ctx, e.Suite.StopTimeout, "Stopped with no endpoints", func(env *aiv1alpha1.VMEnvironment) bool {
		return env.Status.Phase != nil && env.Status.Phase.Name == aiv1alpha1.VMPhaseStopped &&
			!env.Status.Stopping && len(env.Status.Endpoints) == 0
	})
}

// WaitFailedOrPending waits until the phase is Failed or Pending and carries a
// non-empty reason and message (acceptance item 14).
func (e *Environment) WaitFailedOrPending(ctx context.Context, timeout time.Duration) error {
	return e.WaitUntil(ctx, timeout, "Failed or Pending with a reason", func(env *aiv1alpha1.VMEnvironment) bool {
		if env.Status.Phase == nil {
			return false
		}
		p := env.Status.Phase
		return (p.Name == aiv1alpha1.VMPhaseFailed || p.Name == aiv1alpha1.VMPhasePending) &&
			p.Reason != "" && p.Message != ""
	})
}

// WaitAcceptedFalse waits until Accepted is False with a non-empty reason.
func (e *Environment) WaitAcceptedFalse(ctx context.Context, timeout time.Duration) (*metav1.Condition, error) {
	if err := e.WaitUntil(ctx, timeout, "Accepted=False", func(env *aiv1alpha1.VMEnvironment) bool {
		c := apimeta.FindStatusCondition(env.Status.Conditions, string(aiv1alpha1.ConditionAccepted))
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason != ""
	}); err != nil {
		return nil, err
	}
	return e.Condition(aiv1alpha1.ConditionAccepted), nil
}

// WaitCondition waits for the named condition to reach want.
func (e *Environment) WaitCondition(ctx context.Context, timeout time.Duration, t aiv1alpha1.ConditionType, want metav1.ConditionStatus) (*metav1.Condition, error) {
	if err := e.WaitUntil(ctx, timeout, fmt.Sprintf("%s=%s", t, want), func(env *aiv1alpha1.VMEnvironment) bool {
		c := apimeta.FindStatusCondition(env.Status.Conditions, string(t))
		return c != nil && c.Status == want
	}); err != nil {
		return nil, err
	}
	return e.Condition(t), nil
}

// SetRunning requests running=true or false without waiting.
func (e *Environment) SetRunning(ctx context.Context, running bool) error {
	return e.Update(ctx, func(env *aiv1alpha1.VMEnvironment) { env.Spec.Running = running })
}

// Start requests running=true and waits for Ready, returning the duration.
func (e *Environment) Start(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	if err := e.SetRunning(ctx, true); err != nil {
		return 0, err
	}
	if err := e.WaitReady(ctx); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

// Stop requests running=false and waits for Stopped.
func (e *Environment) Stop(ctx context.Context) error {
	if err := e.SetRunning(ctx, false); err != nil {
		return err
	}
	return e.WaitStopped(ctx)
}

// Delete deletes the environment without waiting for its finalizer.
func (e *Environment) Delete(ctx context.Context) error {
	return client.IgnoreNotFound(e.Suite.Client.Delete(ctx, e.obj))
}

// WaitGone waits until the VMEnvironment object no longer exists.
func (e *Environment) WaitGone(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := e.Refresh(ctx)
		if apierrors.IsNotFound(err) || (err != nil && strings.Contains(err.Error(), "not found")) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s/%s to be deleted; last error: %v", e.Namespace, e.Name, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// --- SSH ----------------------------------------------------------------------

// Session is an authenticated SSH connection configuration to a guest. The host
// key was captured from the server and is pinned for every command in it.
type Session struct {
	Dialer  Dialer
	Target  SSHTarget
	Auth    []ssh.AuthMethod
	HostKey ssh.PublicKey
}

// Fingerprint is the server host key's SHA-256 fingerprint, for comparing
// stability across stop/start (item 4).
func (s *Session) Fingerprint() string {
	return ssh.FingerprintSHA256(s.HostKey)
}

// Run executes one command with the session's credentials and pinned key.
func (s *Session) Run(ctx context.Context, command string) (SSHResult, error) {
	return s.Dialer.SSHRun(ctx, s.Target.Addr(), s.Target.User, s.Auth, ssh.FixedHostKey(s.HostKey), command)
}

// RunOK executes a command and returns stdout, or an error carrying the exit
// code and stderr.
func (s *Session) RunOK(ctx context.Context, command string) (string, error) {
	res, err := s.Run(ctx, command)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return res.Stdout, fmt.Errorf("%q exited %d: %s", command, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return res.Stdout, nil
}

// OpenSSH opens a session to the environment's ssh endpoint using the minted
// client key in status.sshClientKeySecret.
func (e *Environment) OpenSSH(ctx context.Context) (*Session, error) {
	ep, ok := e.Endpoint(sshEndpointName)
	if !ok {
		return nil, fmt.Errorf("status published no ssh endpoint (has %v)", e.EndpointNames())
	}
	target, err := ParseSSHAddress(ep.Address)
	if err != nil {
		return nil, err
	}
	ref := e.obj.Status.SSHClientKeySecret
	if ref == nil {
		return nil, fmt.Errorf("status.sshClientKeySecret is empty")
	}
	pem, err := e.secretValue(ctx, ref, sshClientKeySecretKey)
	if err != nil {
		return nil, err
	}
	signer, err := ParseClientKey(pem)
	if err != nil {
		return nil, err
	}
	hostKey, err := e.Suite.Dialer.SSHPresentedHostKey(ctx, target.Addr())
	if err != nil {
		return nil, err
	}
	return &Session{
		Dialer:  e.Suite.Dialer,
		Target:  target,
		Auth:    []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKey: hostKey,
	}, nil
}

// OpenSSHPassword opens a session using the env's password credential from
// status.sshPasswordSecret. The environment must be created with
// spec.ssh.passwordAuth set.
func (e *Environment) OpenSSHPassword(ctx context.Context) (*Session, error) {
	ep, ok := e.Endpoint(sshEndpointName)
	if !ok {
		return nil, fmt.Errorf("status published no ssh endpoint (has %v)", e.EndpointNames())
	}
	target, err := ParseSSHAddress(ep.Address)
	if err != nil {
		return nil, err
	}
	ref := e.obj.Status.SSHPasswordSecret
	if ref == nil {
		return nil, fmt.Errorf("status.sshPasswordSecret is empty")
	}
	pw, err := e.secretValue(ctx, ref, sshPasswordSecretKey)
	if err != nil {
		return nil, err
	}
	hostKey, err := e.Suite.Dialer.SSHPresentedHostKey(ctx, target.Addr())
	if err != nil {
		return nil, err
	}
	return &Session{
		Dialer:  e.Suite.Dialer,
		Target:  target,
		Auth:    []ssh.AuthMethod{ssh.Password(string(pw))},
		HostKey: hostKey,
	}, nil
}

func (e *Environment) secretValue(ctx context.Context, ref *corev1.SecretReference, key string) ([]byte, error) {
	var secret corev1.Secret
	if err := e.Suite.Client.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, &secret); err != nil {
		return nil, fmt.Errorf("reading Secret %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	value, ok := secret.Data[key]
	if !ok {
		return nil, fmt.Errorf("Secret %s/%s has no key %q", ref.Namespace, ref.Name, key)
	}
	return value, nil
}

// --- KubeVirt and derived objects ---------------------------------------------

// GetUnstructured fetches one unstructured object, returning nil,nil on NotFound.
func (e *Environment) GetUnstructured(ctx context.Context, gvk schema.GroupVersionKind, namespace, name string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	err := e.Suite.Client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s %s/%s: %w", gvk.Kind, namespace, name, err)
	}
	return obj, nil
}

// VM returns the KubeVirt VirtualMachine for this environment, or nil.
func (e *Environment) VM(ctx context.Context) (*unstructured.Unstructured, error) {
	return e.GetUnstructured(ctx, vmGVK, e.Namespace, e.Name)
}

// VMI returns the KubeVirt VirtualMachineInstance for this environment, or nil.
func (e *Environment) VMI(ctx context.Context) (*unstructured.Unstructured, error) {
	return e.GetUnstructured(ctx, vmiGVK, e.Namespace, e.Name)
}

// LauncherPods lists the virt-launcher pods for this environment.
func (e *Environment) LauncherPods(ctx context.Context) ([]corev1.Pod, error) {
	var pods corev1.PodList
	err := e.Suite.Client.List(ctx, &pods, client.InNamespace(e.Namespace), client.MatchingLabels{
		vmEnvironmentLabelKey: e.Name,
		virtLauncherLabel:     virtLauncherValue,
	})
	if err != nil {
		return nil, fmt.Errorf("listing launcher pods: %w", err)
	}
	return pods.Items, nil
}

// PVC fetches a claim in the environment's namespace; nil,nil on NotFound.
func (e *Environment) PVC(ctx context.Context, name string) (*corev1.PersistentVolumeClaim, error) {
	var pvc corev1.PersistentVolumeClaim
	err := e.Suite.Client.Get(ctx, types.NamespacedName{Namespace: e.Namespace, Name: name}, &pvc)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading PVC %s: %w", name, err)
	}
	return &pvc, nil
}

// IPClaim fetches the claim named name in the environment's namespace; nil,nil
// on NotFound.
func (e *Environment) IPClaim(ctx context.Context, name string) (*ipamv1alpha1.IPClaim, error) {
	var claim ipamv1alpha1.IPClaim
	err := e.Suite.Client.Get(ctx, types.NamespacedName{Namespace: e.Namespace, Name: name}, &claim)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading IPClaim %s: %w", name, err)
	}
	return &claim, nil
}

var (
	dataVolumeListGVK  = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolumeList"}
	vmListGVK          = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineList"}
	vmiListGVK         = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstanceList"}
	migListGVK         = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstanceMigrationList"}
	listenerSetListGVK = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "ListenerSetList"}
	httpRouteListGVK   = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRouteList"}
	tcpRouteListGVK    = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "TCPRouteList"}
	udpRouteListGVK    = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "UDPRouteList"}
)

func (e *Environment) listUnstructured(ctx context.Context, gvk schema.GroupVersionKind, namespace string, labels client.MatchingLabels) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk)
	var opts []client.ListOption
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	if labels != nil {
		opts = append(opts, labels)
	}
	if err := e.Suite.Client.List(ctx, list, opts...); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// DerivedObjects lists the objects labelled as belonging to this environment.
// It is the basis for "no leftover resources" and "no second VM" assertions.
func (e *Environment) DerivedObjects(ctx context.Context) (map[string][]string, error) {
	out := map[string][]string{}
	sel := client.MatchingLabels{vmEnvironmentLabelKey: e.Name}

	var pods corev1.PodList
	if err := e.Suite.Client.List(ctx, &pods, client.InNamespace(e.Namespace), sel); err != nil {
		return nil, err
	}
	for i := range pods.Items {
		out["Pod"] = append(out["Pod"], pods.Items[i].Name)
	}
	var svcs corev1.ServiceList
	if err := e.Suite.Client.List(ctx, &svcs, client.InNamespace(e.Namespace), sel); err != nil {
		return nil, err
	}
	for i := range svcs.Items {
		out["Service"] = append(out["Service"], svcs.Items[i].Name)
	}
	var secrets corev1.SecretList
	if err := e.Suite.Client.List(ctx, &secrets, client.InNamespace(e.Namespace), sel); err != nil {
		return nil, err
	}
	for i := range secrets.Items {
		out["Secret"] = append(out["Secret"], secrets.Items[i].Name)
	}
	var claims corev1.PersistentVolumeClaimList
	if err := e.Suite.Client.List(ctx, &claims, client.InNamespace(e.Namespace), sel); err != nil {
		return nil, err
	}
	for i := range claims.Items {
		out["PersistentVolumeClaim"] = append(out["PersistentVolumeClaim"], claims.Items[i].Name)
	}
	var ipclaims ipamv1alpha1.IPClaimList
	if err := e.Suite.Client.List(ctx, &ipclaims, client.InNamespace(e.Namespace), sel); err != nil {
		return nil, err
	}
	for i := range ipclaims.Items {
		out["IPClaim"] = append(out["IPClaim"], ipclaims.Items[i].Name)
	}
	for kind, gvk := range map[string]schema.GroupVersionKind{
		"DataVolume":                      dataVolumeListGVK,
		"VirtualMachine":                  vmListGVK,
		"VirtualMachineInstance":          vmiListGVK,
		"VirtualMachineInstanceMigration": migListGVK,
		"ListenerSet":                     listenerSetListGVK,
		"HTTPRoute":                       httpRouteListGVK,
		"TCPRoute":                        tcpRouteListGVK,
		"UDPRoute":                        udpRouteListGVK,
	} {
		items, err := e.listUnstructured(ctx, gvk, e.Namespace, sel)
		if err != nil {
			if apimeta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		for i := range items {
			out[kind] = append(out[kind], items[i].GetName())
		}
	}
	for k := range out {
		slices.Sort(out[k])
	}
	return out, nil
}

// SummaryDerived renders DerivedObjects.
func SummaryDerived(m map[string][]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, m[k]))
	}
	return strings.Join(parts, " ")
}

// WaitNoDerived waits until no object labelled for this environment remains.
func (e *Environment) WaitNoDerived(ctx context.Context, timeout time.Duration) (map[string][]string, error) {
	return e.WaitDerivedWithin(ctx, timeout, nil)
}

// WaitDerivedWithin waits until every object labelled for this environment is
// in allowed (kind -> names that may remain, e.g. a retained disk). A nil
// allowed means nothing may remain.
func (e *Environment) WaitDerivedWithin(ctx context.Context, timeout time.Duration, allowed map[string][]string) (map[string][]string, error) {
	deadline := time.Now().Add(timeout)
	var last map[string][]string
	var lastErr error
	for {
		m, err := e.DerivedObjects(ctx)
		if err != nil {
			lastErr = err
		} else {
			last = m
			if derivedWithin(m, allowed) {
				return m, nil
			}
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return last, fmt.Errorf("timed out waiting for derived objects to be removed: %w", lastErr)
			}
			return last, fmt.Errorf("timed out waiting for derived objects to be removed; still present: %s",
				SummaryDerived(last))
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func derivedWithin(got, allowed map[string][]string) bool {
	for kind, names := range got {
		for _, name := range names {
			if !slices.Contains(allowed[kind], name) {
				return false
			}
		}
	}
	return true
}

// ConsoleRoute returns the console HTTPRoute the controller publishes in the
// console proxy namespace, or nil when it is absent.
func (e *Environment) ConsoleRoute(ctx context.Context) (*unstructured.Unstructured, error) {
	ns := e.Suite.Cluster.ConsoleProxyNamespace
	if ns == "" {
		ns = defaultConsoleProxyEnv
	}
	identity := fmt.Sprintf("%d-%s-%s", len(e.Namespace), e.Namespace, e.Name)
	gvk := schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"}
	return e.GetUnstructured(ctx, gvk, ns, identity+"-vm-console")
}

// ConsolePath is the path prefix under which the console is published.
func (e *Environment) ConsolePath() string {
	return fmt.Sprintf("/dev/%s/%s/console", e.Namespace, e.Name)
}

// ControllerDeployment returns the manager Deployment discovered by preflight.
func (s *Suite) ControllerDeployment(ctx context.Context) (*appsv1.Deployment, error) {
	var d appsv1.Deployment
	key := types.NamespacedName{Namespace: s.Cluster.ManagerNamespace, Name: s.Cluster.ManagerName}
	if err := s.Client.Get(ctx, key, &d); err != nil {
		return nil, fmt.Errorf("reading controller Deployment %s/%s: %w", key.Namespace, key.Name, err)
	}
	return &d, nil
}

// RestartController deletes the controller manager's pods and waits for the
// Deployment to be available again (acceptance item 15).
func (s *Suite) RestartController(ctx context.Context, timeout time.Duration) error {
	d, err := s.ControllerDeployment(ctx)
	if err != nil {
		return err
	}
	sel, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil {
		return fmt.Errorf("controller Deployment selector: %w", err)
	}
	var pods corev1.PodList
	if err := s.Client.List(ctx, &pods, client.InNamespace(d.Namespace), client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return fmt.Errorf("listing controller pods: %w", err)
	}
	killed := 0
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		if err := s.Client.Delete(ctx, p); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting controller pod %s/%s: %w", p.Namespace, p.Name, err)
		}
		killed++
	}
	if killed == 0 {
		return fmt.Errorf("controller Deployment %s/%s has no pod to kill", d.Namespace, d.Name)
	}
	deadline := time.Now().Add(timeout)
	for {
		var fresh appsv1.Deployment
		if err := s.Client.Get(ctx, client.ObjectKeyFromObject(d), &fresh); err == nil {
			avail := deploymentCondition(&fresh, appsv1.DeploymentAvailable)
			if avail != nil && avail.Status == corev1.ConditionTrue && fresh.Status.UpdatedReplicas >= 1 &&
				fresh.Status.ReadyReplicas >= 1 {
				// Ensure the killed pods are gone, not merely replaced in status.
				var remaining corev1.PodList
				_ = s.Client.List(ctx, &remaining, client.InNamespace(d.Namespace), client.MatchingLabelsSelector{Selector: sel})
				old := 0
				for i := range remaining.Items {
					if _, killedBefore := podsByName(pods.Items, remaining.Items[i].Name); killedBefore {
						old++
					}
				}
				if old == 0 {
					return nil
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("controller Deployment %s/%s did not become available after killing %d pod(s)",
				d.Namespace, d.Name, killed)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func podsByName(pods []corev1.Pod, name string) (corev1.Pod, bool) {
	for _, p := range pods {
		if p.Name == name {
			return p, true
		}
	}
	return corev1.Pod{}, false
}
