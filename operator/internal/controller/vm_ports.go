/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// reasonPortPoolExhausted is the Accepted reason when spec.ports asks for
	// more L4 listeners than the configured port range has free.
	reasonPortPoolExhausted = "PortPoolExhausted"

	// reasonPortNameInvalid is the Accepted reason when a spec.ports name is not
	// a valid Kubernetes Service port name.
	reasonPortNameInvalid = "PortNameInvalid"

	// vmHTTPRouteSuffix names the VM form's application HTTPRoute. It stays
	// outside the container form's derived-name space (<environment>-web): a
	// DevEnvironment named lab-vm derives lab-vm-web, so a VMEnvironment named
	// lab using -vm-web would collide with it.
	vmHTTPRouteSuffix = "-vm-http"

	// vmReservedPortMessage is the ending shared by the reserved-name findings.
	vmReservedPortMessage = "is reserved by the platform"

	// vmHTTPRouteMaxRules is the Gateway API HTTPRoute rule limit
	// (spec.rules maxItems).
	vmHTTPRouteMaxRules = 16

	// vmListenerSetMaxListeners is the Gateway API ListenerSet listener limit
	// (spec.listeners maxItems).
	vmListenerSetMaxListeners = 64
)

// vmPortType normalizes an unset port type to the API default (http), so a
// Go-constructed object that skipped defaulting behaves like a stored one.
func vmPortType(p aiv1alpha1.PortSpec) aiv1alpha1.PortType {
	if p.Type == "" {
		return aiv1alpha1.PortTypeHTTP
	}
	return p.Type
}

// vmHasHTTPPorts reports whether the spec exposes any port through the shared
// gateway's HTTP listener.
func vmHasHTTPPorts(env *aiv1alpha1.VMEnvironment) bool {
	for _, p := range env.Spec.Ports {
		if vmPortType(p) == aiv1alpha1.PortTypeHTTP {
			return true
		}
	}
	return false
}

// vmL4PortNames is the endpoint names this environment draws a port from the
// shared pool for: ssh when it is enabled, then every tcp or udp entry of
// spec.ports. Allocation, the ListenerSet, route pruning and endpoint
// assembly all read this one list, so they cannot disagree on what holds a
// listener.
func vmL4PortNames(env *aiv1alpha1.VMEnvironment) []string {
	var names []string
	if vmSSHEnabled(env) {
		names = append(names, sshPortName)
	}
	for _, p := range env.Spec.Ports {
		switch vmPortType(p) {
		case aiv1alpha1.PortTypeTCP, aiv1alpha1.PortTypeUDP:
			names = append(names, p.Name)
		}
	}
	return names
}

// vmL4Exposed reports whether the environment declares any L4 listener.
func vmL4Exposed(env *aiv1alpha1.VMEnvironment) bool {
	return len(vmL4PortNames(env)) > 0
}

// vmL4CapacityNames is vmL4PortNames reduced to the listeners the cluster can
// actually route. SSH is optional, so when the cluster does not serve the
// TCPRoute kind its listener must not consume a pool port; the returned error is
// the TCPRoute mapping error so publication can still report SSH as unavailable.
// Explicit spec.ports listeners are always kept.
func (r *VMEnvironmentReconciler) vmL4CapacityNames(env *aiv1alpha1.VMEnvironment) ([]string, error) {
	names := vmL4PortNames(env)
	if !vmSSHEnabled(env) || r.RESTMapper == nil {
		return names, nil
	}
	_, err := r.RESTMapper.RESTMapping(
		schema.GroupKind{Group: gatewayv1.GroupName, Kind: tcpRouteKind}, gatewayv1.GroupVersion.Version)
	if err == nil || !meta.IsNoMatchError(err) {
		return names, nil
	}
	return slices.DeleteFunc(names, func(n string) bool { return n == sshPortName }), err
}

// vmHasAppL4Ports reports whether spec.ports asks for an L4 application
// listener. SSH alone is not an application request: an SSH-only environment
// keeps reporting SSH publication failure through RouteReady rather than being
// refused by the spec gate.
func vmHasAppL4Ports(env *aiv1alpha1.VMEnvironment) bool {
	for _, p := range env.Spec.Ports {
		switch vmPortType(p) {
		case aiv1alpha1.PortTypeTCP, aiv1alpha1.PortTypeUDP:
			return true
		}
	}
	return false
}

// vmServiceNeeded reports whether the environment needs its guest Service:
// ssh when enabled, and every application port's backend.
func vmServiceNeeded(env *aiv1alpha1.VMEnvironment) bool {
	return vmSSHEnabled(env) || len(env.Spec.Ports) > 0
}

// vmL4Protocol is the transport an allocated endpoint speaks. SSH is TCP and an
// unrecognised name falls back to TCP, matching the container form's helper.
func vmL4Protocol(env *aiv1alpha1.VMEnvironment, name string) corev1.Protocol {
	for _, p := range env.Spec.Ports {
		if p.Name == name {
			return portProtocol(p)
		}
	}
	return corev1.ProtocolTCP
}

// vmServicePortFor is the Service port behind a named endpoint: the guest's
// sshd for ssh, and the declared guest port for every application port.
func vmServicePortFor(env *aiv1alpha1.VMEnvironment, name string) int32 {
	if name == sshPortName {
		return vmSSHPort
	}
	for _, p := range env.Spec.Ports {
		if p.Name == name {
			return p.ContainerPort
		}
	}
	return 0
}

// vmPortFindings reports every spec.ports value the controller refuses before
// creating or scheduling anything: a name the platform already publishes, a
// duplicate name, a TCP and a UDP port claiming one guest port number, and a
// protocol the data plane does not carry.
func vmPortFindings(env *aiv1alpha1.VMEnvironment) []vmSpecFinding {
	reserved := map[string]bool{
		sshPortName:               true,
		consoleVNCEndpointName:    true,
		consoleSerialEndpointName: true,
	}
	var findings []vmSpecFinding
	seen := map[string]bool{}
	tcpPorts := map[int32]string{}
	udpPorts := map[int32]string{}
	httpPorts := 0
	for i, p := range env.Spec.Ports {
		field := fmt.Sprintf("spec.ports[%d]", i)
		if reserved[p.Name] {
			findings = append(findings, vmSpecFinding{
				reason:  reasonPortCollision,
				message: fmt.Sprintf("%s.name %q %s", field, p.Name, vmReservedPortMessage),
			})
		}
		if seen[p.Name] {
			findings = append(findings, vmSpecFinding{
				reason:  reasonPortCollision,
				message: fmt.Sprintf("%s.name %q is declared more than once", field, p.Name),
			})
		}
		seen[p.Name] = true
		if msgs := validation.IsValidPortName(p.Name); len(msgs) > 0 {
			findings = append(findings, vmSpecFinding{
				reason:  reasonPortNameInvalid,
				message: fmt.Sprintf("%s.name %q is not a valid Service port name: %s", field, p.Name, strings.Join(msgs, "; ")),
			})
		}
		switch vmPortType(p) {
		case aiv1alpha1.PortTypeHTTP:
			httpPorts++
			if p.ContainerPort == vmSSHPort {
				findings = append(findings, vmSpecFinding{
					reason: reasonPortCollision,
					message: fmt.Sprintf("%s (%s) uses guest port %d over TCP, which is reserved for the guest's SSH service",
						field, p.Name, p.ContainerPort),
				})
			}
		case aiv1alpha1.PortTypeTCP:
			if p.ContainerPort == vmSSHPort {
				findings = append(findings, vmSpecFinding{
					reason: reasonPortCollision,
					message: fmt.Sprintf("%s (%s) uses guest port %d over TCP, which is reserved for the guest's SSH service",
						field, p.Name, p.ContainerPort),
				})
			}
			if owner, ok := udpPorts[p.ContainerPort]; ok {
				findings = append(findings, vmSpecFinding{
					reason: reasonPortCollision,
					message: fmt.Sprintf("%s (%s, TCP) and %s (%s, UDP) both use guest port %d; a port number is published on one protocol only",
						field, p.Name, owner, owner, p.ContainerPort),
				})
			}
			tcpPorts[p.ContainerPort] = p.Name
		case aiv1alpha1.PortTypeUDP:
			if owner, ok := tcpPorts[p.ContainerPort]; ok {
				findings = append(findings, vmSpecFinding{
					reason: reasonPortCollision,
					message: fmt.Sprintf("%s (%s, UDP) conflicts with %s (TCP) on guest port %d; a port number is published on one protocol only",
						field, p.Name, owner, p.ContainerPort),
				})
			}
			udpPorts[p.ContainerPort] = p.Name
		default:
			findings = append(findings, vmSpecFinding{
				reason:  reasonNotSupported,
				message: fmt.Sprintf("%s (%s).protocol %q is not supported by the data plane", field, p.Name, p.Type),
			})
		}
	}
	if httpPorts > vmHTTPRouteMaxRules {
		findings = append(findings, vmSpecFinding{
			reason: reasonNotSupported,
			message: fmt.Sprintf("spec.ports declares %d http ports; an HTTPRoute carries at most %d rules",
				httpPorts, vmHTTPRouteMaxRules),
		})
	}
	if names := vmL4PortNames(env); len(names) > vmListenerSetMaxListeners {
		findings = append(findings, vmSpecFinding{
			reason: reasonNotSupported,
			message: fmt.Sprintf("the spec needs %d L4 listeners (including SSH when enabled); a ListenerSet carries at most %d listeners",
				len(names), vmListenerSetMaxListeners),
		})
	}
	return findings
}

// vmPortPoolFindings rejects a spec that asks for more L4 listeners than the
// pool has free before the environment is created or scheduled. It reads the
// same ledger the allocator does, excluding this environment's own entries, so
// an environment that already holds its listeners is not refused for them.
func (r *VMEnvironmentReconciler) vmPortPoolFindings(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	cfg VMEnvironmentControllerConfig,
) ([]vmSpecFinding, error) {
	if findings, err := r.vmPortKindFindings(env); err != nil || len(findings) > 0 {
		return findings, err
	}
	if !vmHasAppL4Ports(env) {
		return nil, nil
	}
	names, _ := r.vmL4CapacityNames(env)
	if len(names) == 0 {
		return nil, nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if reader == nil {
		return nil, nil
	}
	allocator := r.ports
	if allocator == nil {
		allocator = sharedPortAllocator
	}
	pool := cfg.portPool()
	selector := client.MatchingLabels{vmEnvironmentLabelKey: env.Name}
	own := ownObjects{labels: selector, uid: env.UID}
	used, err := allocator.usedPorts(ctx, reader, pool, env.Namespace, own)
	if err != nil {
		if meta.IsNoMatchError(err) {
			return []vmSpecFinding{{
				reason:  reasonNotSupported,
				message: "the cluster does not serve the Gateway API L4 route kinds required by spec.ports",
			}}, nil
		}
		return nil, err
	}
	gw := &gatewayv1.Gateway{}
	err = reader.Get(ctx, types.NamespacedName{Namespace: cfg.GatewayNamespace, Name: cfg.GatewayName}, gw)
	switch {
	case err == nil:
		for _, listener := range gw.Spec.Listeners {
			used[listener.Port] = true
		}
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
	default:
		return nil, err
	}
	free := 0
	for p := cfg.L4PortRangeStart; p <= cfg.L4PortRangeEnd; p++ {
		if !used[p] {
			free++
		}
	}
	if free < len(names) {
		return []vmSpecFinding{{
			reason: reasonPortPoolExhausted,
			message: fmt.Sprintf("spec.ports needs %d L4 listener(s) but the port range %d-%d has only %d free",
				len(names), cfg.L4PortRangeStart, cfg.L4PortRangeEnd, free),
		}}, nil
	}
	return nil, nil
}

// vmPortKindFindings rejects a protocol the cluster's data plane cannot carry
// before the environment is created or scheduled. A Gateway API kind the API
// server does not serve is the one capability signal the controller has: a
// standard-channel Gateway API install, for example, has no TCPRoute or
// UDPRoute kind at all. Only spec.ports is checked; SSH keeps its existing
// behaviour of waiting for the platform rather than refusing the guest.
func (r *VMEnvironmentReconciler) vmPortKindFindings(env *aiv1alpha1.VMEnvironment) ([]vmSpecFinding, error) {
	if r.RESTMapper == nil || len(env.Spec.Ports) == 0 {
		return nil, nil
	}
	needHTTP, needTCP, needUDP := false, false, false
	for _, p := range env.Spec.Ports {
		switch vmPortType(p) {
		case aiv1alpha1.PortTypeHTTP:
			needHTTP = true
		case aiv1alpha1.PortTypeTCP:
			needTCP = true
		case aiv1alpha1.PortTypeUDP:
			needUDP = true
		}
	}
	required := []struct {
		kind string
		want bool
	}{
		{httpRouteKind, needHTTP},
		{listenerSetKind, needTCP || needUDP},
		{tcpRouteKind, needTCP},
		{udpRouteKind, needUDP},
	}
	var findings []vmSpecFinding
	for _, req := range required {
		if !req.want {
			continue
		}
		_, err := r.RESTMapper.RESTMapping(
			schema.GroupKind{Group: gatewayv1.GroupName, Kind: req.kind}, gatewayv1.GroupVersion.Version)
		if err == nil {
			continue
		}
		if !meta.IsNoMatchError(err) {
			return nil, err
		}
		findings = append(findings, vmSpecFinding{
			reason:  reasonNotSupported,
			message: fmt.Sprintf("spec.ports requires the Gateway API %s kind, which this cluster does not serve", req.kind),
		})
	}
	return findings, nil
}

// vmHTTPRouteName is the environment's application HTTPRoute. It is bounded to
// the DNS label a served route name should carry, as the other derived routes
// are.
func vmHTTPRouteName(env *aiv1alpha1.VMEnvironment) string {
	return derivedName(env.Name, vmHTTPRouteSuffix)
}

// vmAppPortPath is the sub-path an HTTP application port is published under
// (design §6.4), matching the container form.
func vmAppPortPath(env *aiv1alpha1.VMEnvironment, name string) string {
	return fmt.Sprintf("/dev/%s/%s/port/%s/", env.Namespace, env.Name, name)
}

// desiredVMAppHTTPRoute renders the HTTPRoute that carries every http entry of
// spec.ports to the guest's Service on its declared guest port. The prefix is
// forwarded unchanged, exactly as the container form does.
func desiredVMAppHTTPRoute(env *aiv1alpha1.VMEnvironment, gw *gatewayv1.Gateway) *gatewayv1.HTTPRoute {
	rules := []gatewayv1.HTTPRouteRule{}
	for _, p := range env.Spec.Ports {
		if vmPortType(p) != aiv1alpha1.PortTypeHTTP {
			continue
		}
		rules = append(rules, gatewayv1.HTTPRouteRule{
			Matches: []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{
				Type:  ptr(gatewayv1.PathMatchPathPrefix),
				Value: ptr(vmAppPortPath(env, p.Name)),
			}}},
			BackendRefs: []gatewayv1.HTTPBackendRef{{
				BackendRef: serviceBackendRef(vmSSHServiceName(env), p.ContainerPort),
			}},
		})
	}
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmHTTPRouteName(env),
			Namespace: env.Namespace,
			Labels:    vmLabels(env.Name),
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{gatewayParentRef(gw)},
			},
			Rules: rules,
		},
	}
}

// applyVMAppHTTPRoute creates or updates the application HTTPRoute, returning
// the stored object so its acceptance can be read.
func (r *VMEnvironmentReconciler) applyVMAppHTTPRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	gw *gatewayv1.Gateway,
) (*gatewayv1.HTTPRoute, error) {
	desired := desiredVMAppHTTPRoute(env, gw)
	if err := ctrl.SetControllerReference(env, desired, r.Scheme); err != nil {
		return nil, err
	}
	existing := &gatewayv1.HTTPRoute{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		return desired, r.Create(ctx, desired)
	}
	if err != nil {
		return nil, err
	}
	if !vmOwnedBy(existing, env) {
		return nil, fmt.Errorf("HTTPRoute %s/%s already exists and is not controlled by this environment", desired.Namespace, desired.Name)
	}
	if apiequality.Semantic.DeepEqual(existing.Spec, desired.Spec) &&
		apiequality.Semantic.DeepEqual(existing.Labels, desired.Labels) {
		return existing, nil
	}
	desired.ResourceVersion = existing.ResourceVersion
	return desired, r.Update(ctx, desired)
}

// removeVMAppHTTPRoute withdraws the application HTTPRoute the environment
// owns. A route that is not this environment's is left alone.
func (r *VMEnvironmentReconciler) removeVMAppHTTPRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	route := &gatewayv1.HTTPRoute{}
	route.Name, route.Namespace = vmHTTPRouteName(env), env.Namespace
	err := r.Get(ctx, client.ObjectKeyFromObject(route), route)
	switch {
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return nil
	case err != nil:
		return err
	case !vmOwnedBy(route, env):
		return nil
	}
	if err := r.Delete(ctx, route); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// reconcileVMAppHTTPRoute publishes the application HTTP route. It returns a
// zero state (no message) when the spec has no http port, after withdrawing a
// route left from an earlier spec.
func (r *VMEnvironmentReconciler) reconcileVMAppHTTPRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	cfg VMEnvironmentControllerConfig,
) (vmRouteState, error) {
	if !vmHasHTTPPorts(env) {
		if err := r.removeVMAppHTTPRoute(ctx, env); err != nil {
			return vmRouteState{}, err
		}
		return vmRouteState{}, nil
	}
	gw, unavailable, err := r.vmRouteGateway(ctx, cfg)
	if err != nil {
		return vmRouteState{}, err
	}
	if unavailable.message != "" {
		return unavailable, nil
	}
	route, err := r.applyVMAppHTTPRoute(ctx, env, gw)
	if err != nil {
		reason := reasonRouteCreateFailed
		if meta.IsNoMatchError(err) {
			reason = reasonGatewayAPINotInstalled
		}
		return vmRouteState{reason: reason, message: err.Error()}, nil
	}
	published := publishedRoute{
		kind: httpRouteKind, name: route.Name, generation: route.Generation, parents: route.Status.Parents,
		parentKind: gatewayKind, parentName: gw.Name, parentNamespace: gw.Namespace,
	}
	if rejection := published.rejection(); rejection != "" {
		return vmRouteState{reason: reasonGatewayNotAccepted, message: rejection}, nil
	}
	gwIP := vmGatewayIP(gw, cfg.GatewayIP)
	if gwIP == "" {
		return vmRouteState{reason: reasonGatewayNotReady, message: vmGatewayNoAddressMessage}, nil
	}
	allocator := r.ports
	if allocator == nil {
		allocator = sharedPortAllocator
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	external, err := allocator.externalPortsStrict(ctx, reader, cfg.portPool(), gw,
		map[int32]corev1.Protocol{cfg.HTTPPort: corev1.ProtocolTCP})
	if err != nil {
		return vmRouteState{reason: reasonGatewayNotReady, message: err.Error()}, nil
	}
	return vmRouteState{
		ready:    true,
		reason:   reasonPublished,
		message:  "The application HTTP routes are published on the gateway",
		httpHost: net.JoinHostPort(gwIP, strconv.Itoa(int(external[cfg.HTTPPort]))),
		httpPort: cfg.HTTPPort,
	}, nil
}

// vmListenerPortsSorted returns the endpoint names of ports ordered by their
// allocated listener port, so the ListenerSet and routes are rendered in a
// stable order across reconciles.
func vmListenerPortsSorted(ports map[string]int32) []string {
	names := make([]string, 0, len(ports))
	for name := range ports {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(ports[a], ports[b]), cmp.Compare(a, b))
	})
	return names
}
