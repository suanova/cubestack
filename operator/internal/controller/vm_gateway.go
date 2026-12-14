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
	"fmt"
	"net"
	"strconv"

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
}

// vmListenerSetName is the environment's own ListenerSet, which carries the
// single SSH listener. Its suffix keeps it outside the container form's name
// space (<environment>-l4): no DevEnvironment name derives a name ending in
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

// reconcileSSHRoute publishes the guest's sshd on the shared gateway and returns
// the address a client can connect to. It runs while the environment is stopped
// too, so the port a user was given does not move across a stop/start.
func (r *VMEnvironmentReconciler) reconcileSSHRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment, cfg VMEnvironmentControllerConfig) (vmRouteState, error) {
	gw := &gatewayv1.Gateway{}
	err := r.Get(ctx, types.NamespacedName{Namespace: cfg.GatewayNamespace, Name: cfg.GatewayName}, gw)
	switch {
	case meta.IsNoMatchError(err):
		return vmRouteState{reason: "GatewayAPINotInstalled", message: "Gateway API CRDs are not installed"}, nil
	case apierrors.IsNotFound(err):
		return vmRouteState{reason: "GatewayNotFound",
			message: fmt.Sprintf("Gateway %s/%s not found", cfg.GatewayNamespace, cfg.GatewayName)}, nil
	case err != nil:
		return vmRouteState{}, err
	}

	var (
		port  int32
		set   *gatewayv1.ListenerSet
		route *gatewayv1.TCPRoute
	)
	// The pool has no object of its own: taking a port is a read of the ledger
	// followed by the write that claims it, and the allocator is held across
	// both (design §4.9 / D-VM26).
	err = r.ports.locked(func() error {
		var err error
		port, set, route, err = r.publishSSHRoute(ctx, env, gw, cfg)
		return err
	})
	if err != nil {
		return vmRouteState{reason: "RouteCreateFailed", message: err.Error()}, nil
	}

	gwIP := vmGatewayIP(gw, cfg.GatewayIP)
	if gwIP == "" {
		return vmRouteState{reason: "GatewayNotReady", message: "Gateway has no assigned address"}, nil
	}
	if rejection := listenerSetRejection(set); rejection != "" {
		return vmRouteState{reason: "ListenerNotAccepted", message: rejection}, nil
	}
	published := publishedRoute{
		kind: tcpRouteKind, name: route.Name, generation: route.Generation, parents: route.Status.Parents,
		parentKind: listenerSetKind, parentName: vmListenerSetName(env), parentNamespace: env.Namespace,
	}
	if rejection := published.rejection(); rejection != "" {
		return vmRouteState{reason: "GatewayNotAccepted", message: rejection}, nil
	}
	external, err := r.ports.externalPorts(ctx, r.APIReader, cfg.portPool(), gw,
		map[int32]corev1.Protocol{port: corev1.ProtocolTCP})
	if err != nil {
		return vmRouteState{reason: "GatewayNotReady", message: err.Error()}, nil
	}
	return vmRouteState{
		ready:        true,
		reason:       "Published",
		message:      "The SSH route is published on the gateway",
		address:      fmt.Sprintf("ssh://%s@%s", vmGuestUser, net.JoinHostPort(gwIP, strconv.Itoa(int(external[port])))),
		listenerPort: port,
	}, nil
}

// publishSSHRoute allocates the SSH port, declares it as the environment's own
// gateway listener, and applies the route that attaches to it. Callers hold the
// allocator.
func (r *VMEnvironmentReconciler) publishSSHRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment, gw *gatewayv1.Gateway, cfg VMEnvironmentControllerConfig) (int32, *gatewayv1.ListenerSet, *gatewayv1.TCPRoute, error) {
	pool := cfg.portPool()
	selector := client.MatchingLabels{vmEnvironmentLabelKey: env.Name}
	own := ownObjects{labels: selector, uid: env.UID}
	used, err := r.ports.usedPorts(ctx, r.APIReader, pool, env.Namespace, own)
	if err != nil {
		return 0, nil, nil, err
	}
	held, err := r.ports.heldPorts(ctx, r.APIReader, env.Namespace, selector, env.Status.Endpoints, []string{sshPortName})
	if err != nil {
		return 0, nil, nil, err
	}
	// A listener the platform declares on the Gateway itself outranks every
	// ListenerSet: a collision marks this one Conflicted and it is never
	// programmed, so the port must not be handed out.
	for _, listener := range gw.Spec.Listeners {
		used[listener.Port] = true
	}
	port := r.ports.allocatePort(pool, sshPortName, used, held)
	if port == 0 {
		return 0, nil, nil, fmt.Errorf("no free port in the L4 port range %d-%d", cfg.L4PortRangeStart, cfg.L4PortRangeEnd)
	}
	if err := r.pruneVMTCPRoutes(ctx, env, port); err != nil {
		return 0, nil, nil, err
	}

	set, err := r.applyVMListenerSet(ctx, env, gw, port)
	if err != nil {
		return 0, nil, nil, err
	}
	route, err := r.applyVMTCPRoute(ctx, env, port)
	if err != nil {
		return 0, nil, nil, err
	}
	return port, set, route, nil
}

// pruneVMTCPRoutes removes this environment's routes whose name embeds a port
// other than the one now allocated. A route name is a durable record of the
// port it holds, so a stale one left behind would be a claim nothing releases.
func (r *VMEnvironmentReconciler) pruneVMTCPRoutes(ctx context.Context, env *aiv1alpha1.VMEnvironment, keep int32) error {
	var routes gatewayv1.TCPRouteList
	if err := r.List(ctx, &routes, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	for i := range routes.Items {
		route := &routes.Items[i]
		if tcpRoutePort(route.Name) == keep || !vmOwnedBy(route, env) {
			continue
		}
		if err := r.Delete(ctx, route); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// removeSSHRoute withdraws the listener and route when the spec turns SSH off,// releasing the port. A leftover ListenerSet would keep the number claimed for
// the pool's lifetime.
func (r *VMEnvironmentReconciler) removeSSHRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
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
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	for i := range routes.Items {
		if !vmOwnedBy(&routes.Items[i], env) {
			continue
		}
		if err := r.Delete(ctx, &routes.Items[i]); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// desiredVMListenerSet renders the one TCP listener the SSHRoute needs. The API
// server's defaults are written explicitly so the stored spec compares equal
// across reconciles.
func desiredVMListenerSet(env *aiv1alpha1.VMEnvironment, gw *gatewayv1.Gateway, port int32) *gatewayv1.ListenerSet {
	protocol, routeKind := gatewayv1.TCPProtocolType, tcpRouteKind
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
			Listeners: []gatewayv1.ListenerEntry{{
				Name:     gatewayv1.SectionName(l4ListenerName(sshPortName, protocol, port)),
				Protocol: protocol,
				Port:     port,
				AllowedRoutes: &gatewayv1.AllowedRoutes{
					Kinds: []gatewayv1.RouteGroupKind{{
						Group: ptr(gatewayv1.Group(gatewayAPIGroup)),
						Kind:  gatewayv1.Kind(routeKind),
					}},
					Namespaces: &gatewayv1.RouteNamespaces{From: ptr(gatewayv1.NamespacesFromSame)},
				},
			}},
		},
	}
}

// desiredVMTCPRoute forwards the allocated listener to the guest's sshd Service
// port.
func desiredVMTCPRoute(env *aiv1alpha1.VMEnvironment, port int32) *gatewayv1.TCPRoute {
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
				SectionName: ptr(gatewayv1.SectionName(l4ListenerName(sshPortName, gatewayv1.TCPProtocolType, port))),
			}}},
			Rules: []gatewayv1.TCPRouteRule{{
				BackendRefs: []gatewayv1.BackendRef{serviceBackendRef(vmSSHServiceName(env), vmSSHPort)},
			}},
		},
	}
}

// applyVMListenerSet creates or updates the environment's ListenerSet, returning
// the stored object so its acceptance can be read.
func (r *VMEnvironmentReconciler) applyVMListenerSet(ctx context.Context, env *aiv1alpha1.VMEnvironment, gw *gatewayv1.Gateway, port int32) (*gatewayv1.ListenerSet, error) {
	desired := desiredVMListenerSet(env, gw, port)
	if err := ctrl.SetControllerReference(env, desired, r.Scheme); err != nil {
		return nil, err
	}
	// Read through the API server: this decides whether the ledger already
	// holds the listener, and skipping the write on a stale match would leave
	// the number free for another environment.
	existing := &gatewayv1.ListenerSet{}
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(desired), existing)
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

// applyVMTCPRoute creates or updates the SSH route, returning the stored object
// so its acceptance can be read.
func (r *VMEnvironmentReconciler) applyVMTCPRoute(ctx context.Context, env *aiv1alpha1.VMEnvironment, port int32) (*gatewayv1.TCPRoute, error) {
	desired := desiredVMTCPRoute(env, port)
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
