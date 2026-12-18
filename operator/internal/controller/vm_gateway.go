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
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// vmConsoleSessionAtAnnotationKey is written by vm-console-proxy when a
	// console websocket opens and closes. The controller mirrors it forward-only
	// into status.lastActivityTime.
	vmConsoleSessionAtAnnotationKey = "ai.cubestack.io/console-session-at"

	// vmEnvironmentNamespaceLabelKey and vmEnvironmentUIDAnnotationKey carry the
	// environment's identity onto its console HTTPRoute, which lives in the
	// console proxy's namespace rather than the environment's. Gateway API forbids
	// a cross-namespace owner reference, so ownership is these two plus the
	// environment label the other derived objects carry.
	vmEnvironmentNamespaceLabelKey = "ai.cubestack.io/vm-environment-namespace"
	vmEnvironmentUIDAnnotationKey  = "ai.cubestack.io/vm-environment-uid"

	// reasonConsoleProxyUnavailable is the RouteReady reason when the console
	// proxy Deployment is missing or not available. The guest stays Running and
	// SSH keeps working.
	reasonConsoleProxyUnavailable = "ConsoleProxyUnavailable"

	// Console endpoint names (design §6.5).
	consoleVNCEndpointName    = "vnc"
	consoleSerialEndpointName = "serial"

	// vmGatewayNoAddressMessage is the RouteReady message when the Gateway has
	// no assigned address to publish an endpoint against.
	vmGatewayNoAddressMessage = "Gateway has no assigned address"
)

// errVML4PoolExhausted marks a failed allocation because the configured L4 port
// range has no free port. The pre-start reservation turns it into a
// PortPoolExhausted finding; route publication reports it on RouteReady.
var errVML4PoolExhausted = errors.New("no free port")

// vmRouteState is what the gateway publication did for this pass.
type vmRouteState struct {
	ready   bool
	reason  string
	message string
	// address is the ssh address built from the gateway's own address and the
	// dataplane's port for the allocated listener; listenerPort is the pool
	// port the environment holds, which stays stable across passes.
	address      string
	listenerPort int32
	// gatewayIP is the Gateway's assigned address, and external maps each
	// allocated L4 listener port to the port it is reachable on. Both are
	// present only when the L4 surface was published this pass.
	gatewayIP string
	ports     map[string]int32
	external  map[int32]int32
	// httpHost is the gateway's HTTP listener as host:port when the application
	// HTTP route is ready, and httpPort is that listener's port. httpHost is
	// empty when the application route is not ready, withholding the http port
	// endpoints while leaving the other surfaces published.
	httpHost string
	httpPort int32
	// consoleHost is the gateway's HTTP listener as host:port when both the
	// console route and the proxy are ready. Empty withholds the console
	// endpoints while leaving SSH published.
	consoleHost string
}

// reconcileVMRoutes publishes the environment's access surface: the L4
// listeners and routes (SSH and tcp/udp application ports), the application
// HTTP routes, and the console HTTPRoute. RouteReady is the conjunction of
// every surface the spec asks for, reported under the first one that failed.
func (r *VMEnvironmentReconciler) reconcileVMRoutes(ctx context.Context, env *aiv1alpha1.VMEnvironment, cfg VMEnvironmentControllerConfig) (vmRouteState, error) {
	console, err := r.reconcileConsoleRoute(ctx, env, cfg)
	if err != nil {
		return vmRouteState{}, err
	}
	l4, err := r.reconcileVML4Routes(ctx, env, cfg)
	if err != nil {
		return vmRouteState{}, err
	}
	web, err := r.reconcileVMAppHTTPRoute(ctx, env, cfg)
	if err != nil {
		return vmRouteState{}, err
	}
	return combineVMRouteStates(l4, web, console), nil
}

// combineVMRouteStates merges the per-surface results into one RouteReady
// report. A state with an empty message is a surface the spec does not ask
// for and contributes nothing. The first active surface that failed decides
// the reason and message; the other surfaces' published fields still travel so
// endpoints that did become reachable stay published.
func combineVMRouteStates(states ...vmRouteState) vmRouteState {
	out := vmRouteState{ready: true, reason: reasonPublished}
	for _, s := range states {
		if s.gatewayIP != "" {
			out.gatewayIP = s.gatewayIP
		}
		if s.address != "" {
			out.address, out.listenerPort = s.address, s.listenerPort
		}
		if s.ports != nil {
			out.ports = s.ports
		}
		if s.external != nil {
			out.external = s.external
		}
		if s.httpHost != "" {
			out.httpHost, out.httpPort = s.httpHost, s.httpPort
		}
		if s.consoleHost != "" {
			out.consoleHost = s.consoleHost
		}
		if s.message == "" {
			continue
		}
		if !s.ready {
			if out.ready {
				out.ready, out.reason, out.message = false, s.reason, s.message
			}
			continue
		}
		if out.ready && out.message == "" {
			out.message = s.message
		}
	}
	if out.ready && out.message == "" {
		out.message = "Routes are published on the gateway"
	}
	return out
}

// vmRouteGateway fetches the shared Gateway every route surface attaches to.
// It distinguishes a missing Gateway API install and a missing Gateway object
// from an ordinary API error: the first two are reported on RouteReady, the
// third fails the pass.
func (r *VMEnvironmentReconciler) vmRouteGateway(ctx context.Context, cfg VMEnvironmentControllerConfig) (*gatewayv1.Gateway, vmRouteState, error) {
	gw := &gatewayv1.Gateway{}
	err := r.Get(ctx, types.NamespacedName{Namespace: cfg.GatewayNamespace, Name: cfg.GatewayName}, gw)
	switch {
	case meta.IsNoMatchError(err):
		return nil, vmRouteState{reason: reasonGatewayAPINotInstalled, message: "Gateway API CRDs are not installed"}, nil
	case apierrors.IsNotFound(err):
		return nil, vmRouteState{reason: reasonGatewayNotFound,
			message: fmt.Sprintf("Gateway %s/%s not found", cfg.GatewayNamespace, cfg.GatewayName)}, nil
	case err != nil:
		return nil, vmRouteState{}, err
	}
	return gw, vmRouteState{}, nil
}

// vmListenerSetName is the environment's own ListenerSet, which carries its
// L4 listeners. Its suffix keeps it outside the container form's name space
// (<environment>-l4): no DevEnvironment name derives a name ending in
// "-vm-listeners", so the two forms can share a namespace and a name without
// fighting over one object.
func vmListenerSetName(env *aiv1alpha1.VMEnvironment) string {
	return derivedName(env.Name, vmListenerSetSuffix)
}

// vmTCPRouteName embeds the allocated port, as the container form's routes do:
// the name is a durable record of which port the environment holds.
func vmTCPRouteName(env *aiv1alpha1.VMEnvironment, port int32) string {
	return fmt.Sprintf("%s-tcp-%d", env.Name, port)
}

// vmUDPRouteName is the UDPRoute twin of vmTCPRouteName.
func vmUDPRouteName(env *aiv1alpha1.VMEnvironment, port int32) string {
	return fmt.Sprintf("%s-udp-%d", env.Name, port)
}

// vmPublishedL4Route is one allocated L4 listener's route after publication.
// err holds the error that kept the route from being created at all; route is
// the stored object's published state otherwise.
type vmPublishedL4Route struct {
	name  string
	port  int32
	route publishedRoute
	err   error
}

// vmL4Failure is the first L4 listener failure that decides RouteReady. The
// other listeners keep their addresses even when one fails.
type vmL4Failure struct {
	reason  string
	message string
}

// reconcileVML4Routes publishes every L4 surface: ssh when it is enabled and
// each tcp/udp entry of spec.ports. It runs while the environment is stopped
// too, so the port a user was given does not move across a stop/start. A
// listener whose route or external mapping is not ready stays out of the
// published addresses while the ready listeners keep theirs; RouteReady is
// false so the failing surface remains visible.
func (r *VMEnvironmentReconciler) reconcileVML4Routes(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	cfg VMEnvironmentControllerConfig,
) (vmRouteState, error) {
	if !vmL4Exposed(env) {
		if err := r.removeVML4Routes(ctx, env); err != nil {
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
	allocator := r.portAllocator()
	var (
		ports     map[string]int32
		set       *gatewayv1.ListenerSet
		published []vmPublishedL4Route
	)
	// The pool has no object of its own: taking a port is a read of the ledger
	// followed by the write that claims it, and the allocator is held across
	// both (design §4.9 / D-VM26).
	err = allocator.locked(func() error {
		var err error
		ports, set, published, err = r.publishVML4Routes(ctx, env, gw, cfg)
		return err
	})
	if err != nil {
		return vmRouteState{reason: vmRouteErrorReason(err), message: err.Error()}, nil
	}

	gwIP := vmGatewayIP(gw, cfg.GatewayIP)
	if gwIP == "" {
		return vmRouteState{reason: reasonGatewayNotReady, message: vmGatewayNoAddressMessage}, nil
	}
	setFailure, conflicts := vmListenerSetFailures(set)
	if setFailure != "" {
		return vmRouteState{reason: reasonListenerNotAccepted, message: setFailure}, nil
	}
	return r.vmL4RouteState(ctx, env, cfg, gw, gwIP, ports, conflicts, published, allocator)
}

// vmL4RouteState assembles the published L4 addresses for the listeners whose
// route, ListenerSet entry and external mapping are all ready, and reports the
// first failing listener on RouteReady.
func (r *VMEnvironmentReconciler) vmL4RouteState(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	cfg VMEnvironmentControllerConfig, gw *gatewayv1.Gateway, gwIP string, ports map[string]int32,
	conflicts map[string]string, published []vmPublishedL4Route, allocator *portAllocator,
) (vmRouteState, error) {
	ready, first := vmL4ListenerStates(published, conflicts)
	wanted := make(map[int32]corev1.Protocol, len(ready))
	for name := range ready {
		wanted[ports[name]] = vmL4Protocol(env, name)
	}
	external, missing, err := allocator.externalPortsPartialStrict(ctx, r.routeReader(), cfg.portPool(), gw, wanted)
	if err != nil {
		return vmRouteState{reason: reasonGatewayNotReady, message: err.Error(), gatewayIP: gwIP}, nil
	}
	for _, name := range vmListenerPortsSorted(ports) {
		if !ready[name] {
			continue
		}
		if msg, failed := missing[ports[name]]; failed {
			delete(ready, name)
			if first == nil {
				first = &vmL4Failure{reason: reasonGatewayNotReady, message: msg}
			}
		}
	}
	state := vmRouteState{
		ready:     first == nil,
		reason:    reasonPublished,
		message:   "The application ports are published on the gateway",
		gatewayIP: gwIP,
	}
	if first != nil {
		state.reason, state.message = first.reason, first.message
	}
	state.ports = make(map[string]int32, len(ready))
	state.external = make(map[int32]int32, len(ready))
	for _, name := range vmListenerPortsSorted(ports) {
		if !ready[name] {
			continue
		}
		p := ports[name]
		state.ports[name] = p
		state.external[p] = external[p]
	}
	if vmSSHEnabled(env) {
		if p, ok := state.ports[sshPortName]; ok {
			state.address = fmt.Sprintf("ssh://%s@%s", vmGuestUser, net.JoinHostPort(gwIP, strconv.Itoa(int(state.external[p]))))
			state.listenerPort = p
		}
		if first == nil {
			state.message = "The SSH route is published on the gateway"
		}
	}
	return state, nil
}

// vmListenerSetFailures splits the ListenerSet verdict into a set-level failure
// and per-listener conflicts keyed by endpoint name. A conflict names the
// listener entry; the set being unaccepted fails every listener.
func vmListenerSetFailures(ls *gatewayv1.ListenerSet) (string, map[string]string) {
	if ls == nil {
		return "", nil
	}
	name := fmt.Sprintf("%s %s/%s", listenerSetKind, ls.Namespace, ls.Name)
	reported := false
	for _, cond := range ls.Status.Conditions {
		if cond.Type != string(gatewayv1.ListenerSetConditionAccepted) {
			continue
		}
		if cond.ObservedGeneration != 0 && cond.ObservedGeneration != ls.Generation {
			continue // stale status from a previous generation
		}
		reported = true
		if cond.Status != metav1.ConditionTrue {
			return fmt.Sprintf("%s is not accepted by the gateway: %s: %s", name, cond.Reason, cond.Message), nil
		}
	}
	if !reported {
		return name + " has not been accepted by the gateway", nil
	}
	conflicts := map[string]string{}
	for _, l := range ls.Status.Listeners {
		for _, cond := range l.Conditions {
			if cond.Type == string(gatewayv1.ListenerEntryConditionConflicted) && cond.Status == metav1.ConditionTrue {
				conflicts[l4ListenerEndpoint(l.Name)] = fmt.Sprintf("%s listener %s is conflicted: %s", name, l.Name, cond.Message)
			}
		}
	}
	return "", conflicts
}

// vmL4ListenerStates marks each listener ready unless its ListenerSet entry is
// conflicted, its route was not created, or its route is not accepted. It
// returns the first failure in listener order for RouteReady.
func vmL4ListenerStates(published []vmPublishedL4Route, conflicts map[string]string) (map[string]bool, *vmL4Failure) {
	ready := make(map[string]bool, len(published))
	var first *vmL4Failure
	for _, entry := range published {
		message := conflicts[entry.name]
		reason := reasonListenerNotAccepted
		if message == "" {
			switch {
			case entry.err != nil:
				reason, message = vmRouteErrorReason(entry.err), entry.err.Error()
			default:
				message = entry.route.rejection()
				reason = reasonGatewayNotAccepted
			}
		}
		if message != "" {
			if first == nil {
				first = &vmL4Failure{reason: reason, message: message}
			}
			continue
		}
		ready[entry.name] = true
	}
	return ready, first
}

// vmRouteErrorReason maps a route apply error to the RouteReady reason: an
// absent Gateway API kind is reported as not installed, any other error as a
// failed route creation.
func vmRouteErrorReason(err error) string {
	if meta.IsNoMatchError(err) {
		return reasonGatewayAPINotInstalled
	}
	return reasonRouteCreateFailed
}

// publishVML4Routes allocates the L4 ports, declares them as the environment's
// own gateway listeners, and applies the route that attaches to each. Callers
// hold the allocator.
func (r *VMEnvironmentReconciler) publishVML4Routes(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	gw *gatewayv1.Gateway, cfg VMEnvironmentControllerConfig,
) (map[string]int32, *gatewayv1.ListenerSet, []vmPublishedL4Route, error) {
	pool := cfg.portPool()
	names, sshErr := r.vmL4CapacityNames(env)
	selector := client.MatchingLabels{vmEnvironmentLabelKey: env.Name}
	own := ownObjects{labels: selector, uid: env.UID}
	allocator := r.portAllocator()
	reader := r.routeReader()
	used, err := allocator.usedPorts(ctx, reader, pool, env.Namespace, own)
	if err != nil {
		return nil, nil, nil, err
	}
	held, err := allocator.heldPorts(ctx, reader, env.Namespace, selector, env.Status.Endpoints, names)
	if err != nil {
		return nil, nil, nil, err
	}
	// A listener the platform declares on the Gateway itself outranks every
	// ListenerSet: a collision marks this one Conflicted and it is never
	// programmed, so the port must not be handed out.
	for _, listener := range gw.Spec.Listeners {
		used[listener.Port] = true
	}
	// Reserve every persisted listener port first, so a newly declared name
	// earlier in the spec cannot take a port an existing endpoint's address
	// depends on.
	ports := make(map[string]int32, len(names))
	var unassigned []string
	for _, name := range names {
		if p, ok := held[name]; ok && p >= pool.L4PortRangeStart && p <= pool.L4PortRangeEnd && !used[p] {
			used[p] = true
			ports[name] = p
			continue
		}
		unassigned = append(unassigned, name)
	}
	for _, name := range unassigned {
		port := allocator.allocatePort(pool, name, used, nil)
		if port == 0 {
			return nil, nil, nil, fmt.Errorf("%w in the L4 port range %d-%d",
				errVML4PoolExhausted, cfg.L4PortRangeStart, cfg.L4PortRangeEnd)
		}
		ports[name] = port
	}
	if err := r.pruneVML4Routes(ctx, env, ports); err != nil {
		return nil, nil, nil, err
	}

	set, err := r.applyVMListenerSet(ctx, env, gw, ports)
	if err != nil {
		return nil, nil, nil, err
	}
	published := make([]vmPublishedL4Route, 0, len(ports)+1)
	if sshErr != nil {
		// SSH was left out of the allocation because the cluster cannot route it;
		// keep its entry so RouteReady still reports the missing TCPRoute kind.
		published = append(published, vmPublishedL4Route{name: sshPortName, err: sshErr})
	}
	for _, name := range vmListenerPortsSorted(ports) {
		port := ports[name]
		if vmL4Protocol(env, name) == corev1.ProtocolUDP {
			route, err := r.applyVMUDPRoute(ctx, env, name, port)
			if err != nil {
				// A route that cannot be written fails only its own listener:
				// the other listeners still publish, and RouteReady reports
				// this route's error.
				published = append(published, vmPublishedL4Route{name: name, port: port, err: err})
				continue
			}
			published = append(published, vmPublishedL4Route{
				name: name, port: port,
				route: publishedRoute{
					kind: udpRouteKind, name: route.Name, generation: route.Generation, parents: route.Status.Parents,
					parentKind: listenerSetKind, parentName: vmListenerSetName(env), parentNamespace: env.Namespace,
				},
			})
			continue
		}
		route, err := r.applyVMTCPRoute(ctx, env, name, port)
		if err != nil {
			// Same per-listener rule as UDP: an optional SSH route on a cluster
			// without the TCPRoute kind, or a failed route write, stays out of
			// the published addresses while the other listeners keep theirs.
			published = append(published, vmPublishedL4Route{name: name, port: port, err: err})
			continue
		}
		published = append(published, vmPublishedL4Route{
			name: name, port: port,
			route: publishedRoute{
				kind: tcpRouteKind, name: route.Name, generation: route.Generation, parents: route.Status.Parents,
				parentKind: listenerSetKind, parentName: vmListenerSetName(env), parentNamespace: env.Namespace,
			},
		})
	}
	return ports, set, published, nil
}

// pruneVML4Routes removes this environment's TCP and UDP routes whose name
// embeds a port no longer in the desired set for that protocol. A route name is
// a durable record of the port it holds, so a stale one left behind would be a
// claim nothing releases.
func (r *VMEnvironmentReconciler) pruneVML4Routes(ctx context.Context, env *aiv1alpha1.VMEnvironment, desired map[string]int32) error {
	desiredTCP := make(map[int32]bool, len(desired))
	desiredUDP := make(map[int32]bool, len(desired))
	for name, p := range desired {
		if vmL4Protocol(env, name) == corev1.ProtocolUDP {
			desiredUDP[p] = true
		} else {
			desiredTCP[p] = true
		}
	}
	var routes gatewayv1.TCPRouteList
	if err := r.List(ctx, &routes, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil && !meta.IsNoMatchError(err) {
		return err
	} else if err == nil {
		for i := range routes.Items {
			route := &routes.Items[i]
			if desiredTCP[tcpRoutePort(route.Name)] || !vmOwnedBy(route, env) {
				continue
			}
			if err := r.Delete(ctx, route); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	var udpRoutes gatewayv1.UDPRouteList
	if err := r.List(ctx, &udpRoutes, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil && !meta.IsNoMatchError(err) {
		return err
	} else if err == nil {
		for i := range udpRoutes.Items {
			route := &udpRoutes.Items[i]
			if desiredUDP[udpRoutePort(route.Name)] || !vmOwnedBy(route, env) {
				continue
			}
			if err := r.Delete(ctx, route); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

// reserveVML4Ports claims the environment's L4 listeners before a guest is
// asked to start, so another environment cannot take the last free pool port
// between the preflight check and route publication. The ListenerSet and routes
// it writes are the same ones reconcileVMRoutes publishes; they are the ledger
// the pool is read from. A missing Gateway API or Gateway is returned as the
// unavailable verdict so the caller requeues the start without writing the VM
// as running; every requested route that failed to apply is returned as an
// error, exempting only the optional SSH route on a cluster without the
// TCPRoute kind.
func (r *VMEnvironmentReconciler) reserveVML4Ports(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	cfg VMEnvironmentControllerConfig,
) ([]vmSpecFinding, vmRouteState, error) {
	if !vmHasAppL4Ports(env) {
		return nil, vmRouteState{}, nil
	}
	gw, unavailable, err := r.vmRouteGateway(ctx, cfg)
	if err != nil {
		return nil, vmRouteState{}, err
	}
	if unavailable.message != "" {
		return nil, unavailable, nil
	}
	allocator := r.portAllocator()
	var published []vmPublishedL4Route
	err = allocator.locked(func() error {
		_, _, published, err = r.publishVML4Routes(ctx, env, gw, cfg)
		return err
	})
	if err != nil {
		if errors.Is(err, errVML4PoolExhausted) {
			return []vmSpecFinding{{reason: reasonPortPoolExhausted, message: err.Error()}}, vmRouteState{}, nil
		}
		return nil, vmRouteState{}, err
	}
	if err := vmPublishedL4RouteFailure(published); err != nil {
		return nil, vmRouteState{}, err
	}
	return nil, vmRouteState{}, nil
}

// vmPublishedL4RouteFailure reports the first requested L4 route the pre-start
// reservation could not write. Every application listener is required; the SSH
// route is optional on a cluster without the TCPRoute kind.
func vmPublishedL4RouteFailure(published []vmPublishedL4Route) error {
	for _, entry := range published {
		if entry.err == nil {
			continue
		}
		if entry.name == sshPortName && meta.IsNoMatchError(entry.err) {
			continue
		}
		return entry.err
	}
	return nil
}

// removeVML4Routes withdraws the ListenerSet and all TCP/UDP routes the spec no
// longer asks for, releasing their pool numbers. A leftover ListenerSet would
// keep the numbers claimed for the pool's lifetime.
func (r *VMEnvironmentReconciler) removeVML4Routes(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	set := &gatewayv1.ListenerSet{}
	set.Name, set.Namespace = vmListenerSetName(env), env.Namespace
	err := r.Get(ctx, client.ObjectKeyFromObject(set), set)
	switch {
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		// nothing declared, or no ListenerSet kind at all
	case err != nil:
		return err
	case !vmOwnedBy(set, env):
		// a foreign object with the same name is reported by the spec gate
	default:
		if err := r.Delete(ctx, set); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	var routes gatewayv1.TCPRouteList
	if err := r.List(ctx, &routes, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil && !meta.IsNoMatchError(err) {
		return err
	} else if err == nil {
		for i := range routes.Items {
			if !vmOwnedBy(&routes.Items[i], env) {
				continue
			}
			if err := r.Delete(ctx, &routes.Items[i]); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	var udpRoutes gatewayv1.UDPRouteList
	if err := r.List(ctx, &udpRoutes, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil && !meta.IsNoMatchError(err) {
		return err
	} else if err == nil {
		for i := range udpRoutes.Items {
			if !vmOwnedBy(&udpRoutes.Items[i], env) {
				continue
			}
			if err := r.Delete(ctx, &udpRoutes.Items[i]); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

// portAllocator is the process-wide allocator unless a test installed its own,
// keeping a reconciler built outside SetupWithManager from dereferencing nil.
func (r *VMEnvironmentReconciler) portAllocator() *portAllocator {
	if r.ports != nil {
		return r.ports
	}
	return sharedPortAllocator
}

// routeReader prefers the uncached APIReader for reads that decide a port or a
// published address, falling back to the cached client in tests.
func (r *VMEnvironmentReconciler) routeReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// vmConsolePath is the path prefix under which the environment's console is
// published (design §6.1). It is longer than a DevEnvironment's /dev/<ns>/<name>/
// prefix, so Gateway API's longest-match precedence sends console requests here.
func vmConsolePath(env *aiv1alpha1.VMEnvironment) string {
	return fmt.Sprintf("/dev/%s/%s/console", env.Namespace, env.Name)
}

// vmConsoleRouteName embeds the environment's namespace as well as its name:
// the route lives in the console proxy's namespace, shared by every project, so
// two environments of one name in different namespaces must not collide.
func vmConsoleRouteName(env *aiv1alpha1.VMEnvironment) string {
	// The namespace length makes the concatenation unambiguous: (a, b-c) and
	// (a-b, c) otherwise both flatten to a-b-c.
	identity := fmt.Sprintf("%d-%s-%s", len(env.Namespace), env.Namespace, env.Name)
	return derivedName(identity, "-vm-console")
}

// reconcileConsoleRoute publishes the environment's console HTTPRoute in the
// console proxy's namespace and reports whether both the route and the proxy
// are ready. The route is applied even while the proxy is down so it is ready
// the moment the proxy returns.
func (r *VMEnvironmentReconciler) reconcileConsoleRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment, cfg VMEnvironmentControllerConfig) (vmRouteState, error) {
	gw, unavailable, err := r.vmRouteGateway(ctx, cfg)
	if err != nil {
		return vmRouteState{}, err
	}
	if unavailable.message != "" {
		return unavailable, nil
	}

	route, err := r.applyVMConsoleRoute(ctx, env, gw, cfg)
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
	external, err := r.portAllocator().externalPorts(ctx, r.routeReader(), cfg.portPool(), gw,
		map[int32]corev1.Protocol{cfg.HTTPPort: corev1.ProtocolTCP})
	if err != nil {
		return vmRouteState{reason: reasonGatewayNotReady, message: err.Error()}, nil
	}
	problem, err := r.vmConsoleProxyProblem(ctx, cfg)
	if err != nil {
		return vmRouteState{}, err
	}
	if problem != "" {
		return vmRouteState{reason: reasonConsoleProxyUnavailable, message: problem}, nil
	}
	return vmRouteState{
		ready:       true,
		reason:      reasonPublished,
		message:     "The console route is published on the gateway",
		consoleHost: net.JoinHostPort(gwIP, strconv.Itoa(int(external[cfg.HTTPPort]))),
	}, nil
}

// vmConsoleProxyProblem reports why the console proxy Deployment is not serving,
// or "" when it is available. It reads the Deployment the chart installs beside
// the manager.
func (r *VMEnvironmentReconciler) vmConsoleProxyProblem(ctx context.Context, cfg VMEnvironmentControllerConfig) (string, error) {
	proxy := &appsv1.Deployment{}
	err := r.Get(ctx, types.NamespacedName{Namespace: cfg.ConsoleProxyNamespace, Name: cfg.ConsoleProxyName}, proxy)
	if apierrors.IsNotFound(err) {
		return fmt.Sprintf("Console proxy %s/%s not found", cfg.ConsoleProxyNamespace, cfg.ConsoleProxyName), nil
	}
	if err != nil {
		return "", err
	}
	// A Deployment scaled to zero keeps Available=True, so the condition alone
	// cannot tell whether any proxy replica is serving.
	if proxy.Spec.Replicas != nil && *proxy.Spec.Replicas == 0 {
		return fmt.Sprintf("Console proxy %s/%s is scaled to zero", cfg.ConsoleProxyNamespace, cfg.ConsoleProxyName), nil
	}
	condition := vmDeploymentCondition(proxy, appsv1.DeploymentAvailable)
	if condition == nil || condition.Status != corev1.ConditionTrue || proxy.Status.AvailableReplicas < 1 {
		return fmt.Sprintf("Console proxy %s/%s is not available", cfg.ConsoleProxyNamespace, cfg.ConsoleProxyName), nil
	}
	return "", nil
}

// vmDeploymentCondition finds one condition on a Deployment status.
func vmDeploymentCondition(deployment *appsv1.Deployment, conditionType appsv1.DeploymentConditionType) *appsv1.DeploymentCondition {
	for i := range deployment.Status.Conditions {
		if deployment.Status.Conditions[i].Type == conditionType {
			return &deployment.Status.Conditions[i]
		}
	}
	return nil
}

// desiredVMConsoleRoute renders the HTTPRoute that carries the environment's
// console path to the console proxy Service. It lives in the proxy's namespace,
// so the backend needs no ReferenceGrant; the rule disables the Gateway's
// request timeouts because a console websocket lives as long as the user's view.
func desiredVMConsoleRoute(env *aiv1alpha1.VMEnvironment, gw *gatewayv1.Gateway, cfg VMEnvironmentControllerConfig) *gatewayv1.HTTPRoute {
	labels := vmLabels(env.Name)
	labels[vmEnvironmentNamespaceLabelKey] = env.Namespace
	zero := ptr(gatewayv1.Duration("0s"))
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmConsoleRouteName(env),
			Namespace: cfg.ConsoleProxyNamespace,
			Labels:    labels,
			Annotations: map[string]string{
				vmEnvironmentUIDAnnotationKey: string(env.UID),
			},
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{gatewayParentRef(gw)},
			},
			Rules: []gatewayv1.HTTPRouteRule{{
				Matches: []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{
					Type:  ptr(gatewayv1.PathMatchPathPrefix),
					Value: ptr(vmConsolePath(env)),
				}}},
				BackendRefs: []gatewayv1.HTTPBackendRef{{
					BackendRef: serviceBackendRef(cfg.ConsoleProxyName, cfg.HTTPPort),
				}},
				Timeouts: &gatewayv1.HTTPRouteTimeouts{Request: zero, BackendRequest: zero},
			}},
		},
	}
}

// applyVMConsoleRoute creates or updates the console HTTPRoute, returning the
// stored object so its acceptance can be read. Ownership is label/annotation
// rather than an owner reference: a cross-namespace owner reference is invalid.
func (r *VMEnvironmentReconciler) applyVMConsoleRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment, gw *gatewayv1.Gateway, cfg VMEnvironmentControllerConfig) (*gatewayv1.HTTPRoute, error) {
	desired := desiredVMConsoleRoute(env, gw, cfg)
	existing := &gatewayv1.HTTPRoute{}
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		return desired, r.Create(ctx, desired)
	}
	if err != nil {
		return nil, err
	}
	if !vmConsoleRouteOwnedBy(existing, env) {
		return nil, fmt.Errorf("HTTPRoute %s/%s already exists and is not controlled by this environment", desired.Namespace, desired.Name)
	}
	if apiequality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
		return existing, nil
	}
	desired.ResourceVersion = existing.ResourceVersion
	return desired, r.Update(ctx, desired)
}

// vmConsoleRouteOwnedBy reports whether the route carries the environment's
// identity. The UID keeps a recreated environment from adopting a route an
// earlier incarnation left behind.
func vmConsoleRouteOwnedBy(route client.Object, env *aiv1alpha1.VMEnvironment) bool {
	labels := route.GetLabels()
	if labels[vmEnvironmentLabelKey] != env.Name || labels[vmEnvironmentNamespaceLabelKey] != env.Namespace {
		return false
	}
	return route.GetAnnotations()[vmEnvironmentUIDAnnotationKey] == string(env.UID)
}

// removeVMConsoleRoute withdraws the console HTTPRoute the environment owns. A
// route that is not this environment's is left alone.
func (r *VMEnvironmentReconciler) removeVMConsoleRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	cfg := r.Config.defaulted()
	route := &gatewayv1.HTTPRoute{}
	route.Name, route.Namespace = vmConsoleRouteName(env), cfg.ConsoleProxyNamespace
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(route), route)
	switch {
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return nil
	case err != nil:
		return err
	case !vmConsoleRouteOwnedBy(route, env):
		return nil
	}
	if err := r.Delete(ctx, route); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// desiredVMListenerSet renders one listener per allocated endpoint. The API
// server's defaults are written explicitly so the stored spec compares equal
// across reconciles.
func desiredVMListenerSet(env *aiv1alpha1.VMEnvironment, gw *gatewayv1.Gateway, ports map[string]int32) *gatewayv1.ListenerSet {
	listeners := make([]gatewayv1.ListenerEntry, 0, len(ports))
	for _, name := range vmListenerPortsSorted(ports) {
		port := ports[name]
		protocol, routeKind := l4ListenerFor(vmL4Protocol(env, name))
		listeners = append(listeners, gatewayv1.ListenerEntry{
			Name:     gatewayv1.SectionName(l4ListenerName(name, protocol, port)),
			Protocol: protocol,
			Port:     port,
			AllowedRoutes: &gatewayv1.AllowedRoutes{
				Kinds: []gatewayv1.RouteGroupKind{{
					Group: ptr(gatewayv1.Group(gatewayAPIGroup)),
					Kind:  gatewayv1.Kind(routeKind),
				}},
				Namespaces: &gatewayv1.RouteNamespaces{From: ptr(gatewayv1.NamespacesFromSame)},
			},
		})
	}
	return &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmListenerSetName(env),
			Namespace: env.Namespace,
			Labels:    vmLabels(env.Name),
		},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{
				Group:     ptr(gatewayv1.Group(gatewayAPIGroup)),
				Kind:      ptr(gatewayv1.Kind(gatewayKind)),
				Namespace: ptr(gatewayv1.Namespace(gw.Namespace)),
				Name:      gatewayv1.ObjectName(gw.Name),
			},
			Listeners: listeners,
		},
	}
}

// desiredVMTCPRoute forwards the allocated TCP listener to the matching Service
// port: ssh for the SSH endpoint, the declared guest port for an application
// port.
func desiredVMTCPRoute(env *aiv1alpha1.VMEnvironment, name string, port int32) *gatewayv1.TCPRoute {
	return &gatewayv1.TCPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmTCPRouteName(env, port),
			Namespace: env.Namespace,
			Labels:    vmLabels(env.Name),
		},
		Spec: gatewayv1.TCPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Group:       ptr(gatewayv1.Group(gatewayAPIGroup)),
				Kind:        ptr(gatewayv1.Kind(listenerSetKind)),
				Namespace:   ptr(gatewayv1.Namespace(env.Namespace)),
				Name:        gatewayv1.ObjectName(vmListenerSetName(env)),
				SectionName: ptr(gatewayv1.SectionName(l4ListenerName(name, gatewayv1.TCPProtocolType, port))),
			}}},
			Rules: []gatewayv1.TCPRouteRule{{
				BackendRefs: []gatewayv1.BackendRef{serviceBackendRef(vmSSHServiceName(env), vmServicePortFor(env, name))},
			}},
		},
	}
}

// desiredVMUDPRoute is the UDPRoute twin of desiredVMTCPRoute.
func desiredVMUDPRoute(env *aiv1alpha1.VMEnvironment, name string, port int32) *gatewayv1.UDPRoute {
	return &gatewayv1.UDPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmUDPRouteName(env, port),
			Namespace: env.Namespace,
			Labels:    vmLabels(env.Name),
		},
		Spec: gatewayv1.UDPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Group:       ptr(gatewayv1.Group(gatewayAPIGroup)),
				Kind:        ptr(gatewayv1.Kind(listenerSetKind)),
				Namespace:   ptr(gatewayv1.Namespace(env.Namespace)),
				Name:        gatewayv1.ObjectName(vmListenerSetName(env)),
				SectionName: ptr(gatewayv1.SectionName(l4ListenerName(name, gatewayv1.UDPProtocolType, port))),
			}}},
			Rules: []gatewayv1.UDPRouteRule{{
				BackendRefs: []gatewayv1.BackendRef{serviceBackendRef(vmSSHServiceName(env), vmServicePortFor(env, name))},
			}},
		},
	}
}

// applyVMListenerSet creates or updates the environment's ListenerSet, returning
// the stored object so its acceptance can be read.
func (r *VMEnvironmentReconciler) applyVMListenerSet(ctx context.Context, env *aiv1alpha1.VMEnvironment, gw *gatewayv1.Gateway, ports map[string]int32) (*gatewayv1.ListenerSet, error) {
	desired := desiredVMListenerSet(env, gw, ports)
	if err := ctrl.SetControllerReference(env, desired, r.Scheme); err != nil {
		return nil, err
	}
	// Read through the API server: this decides whether the ledger already
	// holds the listener, and skipping the write on a stale match would leave
	// the number free for another environment.
	existing := &gatewayv1.ListenerSet{}
	err := r.routeReader().Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		return desired, r.Create(ctx, desired)
	}
	if err != nil {
		return nil, err
	}
	if !vmOwnedBy(existing, env) {
		return nil, fmt.Errorf("ListenerSet %s/%s already exists and is not controlled by this environment", env.Namespace, desired.Name)
	}
	if apiequality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
		return existing, nil
	}
	desired.ResourceVersion = existing.ResourceVersion
	return desired, r.Update(ctx, desired)
}

// applyVMTCPRoute creates or updates one TCP route, returning the stored object
// so its acceptance can be read.
func (r *VMEnvironmentReconciler) applyVMTCPRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment, name string, port int32) (*gatewayv1.TCPRoute, error) {
	desired := desiredVMTCPRoute(env, name, port)
	if err := ctrl.SetControllerReference(env, desired, r.Scheme); err != nil {
		return nil, err
	}
	existing := &gatewayv1.TCPRoute{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		return desired, r.Create(ctx, desired)
	}
	if err != nil {
		return nil, err
	}
	if !vmOwnedBy(existing, env) {
		return nil, fmt.Errorf("TCPRoute %s/%s already exists and is not controlled by this environment", env.Namespace, desired.Name)
	}
	if apiequality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
		return existing, nil
	}
	desired.ResourceVersion = existing.ResourceVersion
	return desired, r.Update(ctx, desired)
}

// applyVMUDPRoute creates or updates one UDP route, returning the stored object
// so its acceptance can be read.
func (r *VMEnvironmentReconciler) applyVMUDPRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment, name string, port int32) (*gatewayv1.UDPRoute, error) {
	desired := desiredVMUDPRoute(env, name, port)
	if err := ctrl.SetControllerReference(env, desired, r.Scheme); err != nil {
		return nil, err
	}
	existing := &gatewayv1.UDPRoute{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		return desired, r.Create(ctx, desired)
	}
	if err != nil {
		return nil, err
	}
	if !vmOwnedBy(existing, env) {
		return nil, fmt.Errorf("UDPRoute %s/%s already exists and is not controlled by this environment", env.Namespace, desired.Name)
	}
	if apiequality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
		return existing, nil
	}
	desired.ResourceVersion = existing.ResourceVersion
	return desired, r.Update(ctx, desired)
}

// vmGatewayIP prefers the Gateway's first status address, falling back to the
// configured static address.
func vmGatewayIP(gw *gatewayv1.Gateway, configured string) string {
	for _, addr := range gw.Status.Addresses {
		if addr.Value != "" {
			return addr.Value
		}
	}
	return configured
}

// enqueueAllVMEnvironments maps a shared-object change (a Gateway address, or
// another environment's allocated port) to every VM environment.
func (r *VMEnvironmentReconciler) enqueueAllVMEnvironments(ctx context.Context, _ client.Object) []reconcile.Request {
	list := &aiv1alpha1.VMEnvironmentList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
	}
	return reqs
}

// enqueueForVMPortRelease maps a change to an entry in the shared port ledger —
// a ListenerSet or a legacy TCPRoute attached to the configured Gateway — to
// every VM environment. The pool has no object of its own (::portAllocator), so
// its entries are what is watched: a port released by another environment wakes
// one that is waiting for one, instead of the wait lasting until a poll.
func (r *VMEnvironmentReconciler) enqueueForVMPortRelease(ctx context.Context, obj client.Object) []reconcile.Request {
	cfg := r.Config.defaulted()
	switch entry := obj.(type) {
	case *gatewayv1.ListenerSet:
		if !listenerSetParentsToGateway(entry, cfg.GatewayName, cfg.GatewayNamespace) {
			return nil
		}
	case *gatewayv1.TCPRoute:
		if !routeParentsTo(entry.Spec.ParentRefs, entry.Namespace, cfg.GatewayName, cfg.GatewayNamespace) {
			return nil
		}
	default:
		return nil
	}
	return r.enqueueAllVMEnvironments(ctx, obj)
}

// enqueueForVMConsoleProxy maps a change to the console proxy Deployment's
// availability to every VM environment: its RouteReady carries the proxy's
// state, so the environments recover as soon as the proxy does.
func (r *VMEnvironmentReconciler) enqueueForVMConsoleProxy(ctx context.Context, obj client.Object) []reconcile.Request {
	cfg := r.Config.defaulted()
	if obj.GetNamespace() != cfg.ConsoleProxyNamespace || obj.GetName() != cfg.ConsoleProxyName {
		return nil
	}
	return r.enqueueAllVMEnvironments(ctx, obj)
}

// enqueueForVMHTTPRoute maps a change to an HTTPRoute back to the environment
// named by its labels. The console route lives in the console proxy's namespace
// and carries the environment's namespace on a label; the application route
// lives in the environment's own namespace.
func (r *VMEnvironmentReconciler) enqueueForVMHTTPRoute(_ context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	envName := labels[vmEnvironmentLabelKey]
	if envName == "" {
		return nil
	}
	envNamespace := labels[vmEnvironmentNamespaceLabelKey]
	if envNamespace == "" {
		envNamespace = obj.GetNamespace()
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: envNamespace, Name: envName}}}
}

// vmEnqueueForInstance maps the VMI KubeVirt creates back to its environment
// through the label the VM template carries.
func vmEnqueueForInstance(_ context.Context, obj client.Object) []reconcile.Request {
	envName := obj.GetLabels()[vmEnvironmentLabelKey]
	if envName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: obj.GetNamespace(), Name: envName}}}
}
