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

// +kubebuilder:rbac:groups=ai.cubestack.io,resources=inferenceservices,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=ai.cubestack.io,resources=inferenceservices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=ai.cubestack.io,resources=inferenceruntimeprofiles,verbs=get;list;watch
// +kubebuilder:rbac:groups=ai.cubestack.io,resources=modelversions,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=leaderworkerset.x-k8s.io,resources=leaderworkersets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=aigateway.envoyproxy.io,resources=aigatewayroutes,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=aigateway.envoyproxy.io,resources=aiservicebackends,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=referencegrants,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=backends,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	aigwv1beta1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	egv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/internal/renderer"
)

// InferenceServiceReconciler resolves the referenced profile, model version
// and asset sources (Resolved), validates and renders the profile templates
// (Rendered), provisions the rendered asset ConfigMaps and the model PVC
// (Provisioned), and applies the Services and workloads of every role with
// dependency gating (WorkloadsApplied). The profile revision is adopted only
// after a fully successful apply.
type InferenceServiceReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// GatewayName and GatewayNamespace select the platform Gateway the
	// catalog entry of a published service attaches to (spec.parentRefs).
	GatewayName      string
	GatewayNamespace string
	// CatalogHostname, when set, is surfaced in status.endpoint.public so the
	// Agent Router can advertise the shared catalog's host. It is a display
	// value only — it no longer gates publishing.
	CatalogHostname string
	// AgentRouterAvailable reports whether the cluster serves the Agent
	// Router CRDs. Probed once at startup (AgentRouterAvailable below).
	AgentRouterAvailable bool
	// RESTMapper probes optional CRDs at reconcile time (the ServiceMonitor
	// CRD today). The manager's mapper is dynamic — it re-discovers a kind it
	// reported missing — so a CRD installed after startup is picked up on the
	// next pass instead of needing an operator restart. A nil mapper disables
	// the optional-CRD resources (no probe, no retry).
	RESTMapper meta.RESTMapper
	// APIReader reads straight from the API server instead of the manager's
	// cache: the workload-Pod failure check lists Events with field selectors,
	// which the cache does not index.
	APIReader client.Reader
	// Recorder emits lifecycle Events on the service; nil skips emission.
	Recorder events.EventRecorder
}

// serviceMonitorCRDName is the ServiceMonitor CRD the per-reconcile probe looks
// for. Its creation or deletion re-runs every InferenceService: the monitors
// are monitoring infrastructure applied per pass, so the dependency changing
// changes what a pass produces even though no service object changed.
const serviceMonitorCRDName = "servicemonitors.monitoring.coreos.com"

// ServiceMonitorAvailable reports whether the cluster serves the
// monitoring.coreos.com ServiceMonitor CRD. The ServiceMonitors scraping the
// role Services are optional monitoring infrastructure: where
// prometheus-operator is not installed, the controller skips them rather than
// failing every InferenceService on an unknown kind. The caller probes this on
// every reconcile, so an install that lands after startup is still picked up.
func ServiceMonitorAvailable(mapper meta.RESTMapper) bool {
	_, err := mapper.RESTMapping(
		monitoringv1.SchemeGroupVersion.WithKind("ServiceMonitor").GroupKind(),
		monitoringv1.SchemeGroupVersion.Version,
	)
	return err == nil
}

// AgentRouterAvailable reports whether the cluster serves the Agent Router
// kinds the published-route path needs: the ai-gateway CRDs (AIGatewayRoute,
// AIServiceBackend) and the Envoy Gateway Backend they reference. A cluster
// without them still reconciles InferenceServices: publish degrades to
// RouteReady=False with reason AgentRouterUnavailable instead of failing on an
// unknown kind. All the kinds are probed together because the guarded setup
// registers an Owns/Watches for each of them — a cluster serving only some of
// them would otherwise abort controller startup, the very failure the guard
// exists to prevent. Probed once at startup.
func AgentRouterAvailable(mapper meta.RESTMapper) bool {
	for _, gvk := range []schema.GroupVersionKind{
		aigwv1beta1.SchemeGroupVersion.WithKind("AIGatewayRoute"),
		aigwv1beta1.SchemeGroupVersion.WithKind("AIServiceBackend"),
		egv1alpha1.SchemeGroupVersion.WithKind("Backend"),
	} {
		if _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
			return false
		}
	}
	return true
}

// Reconcile runs the render pipeline's generation steps (design §4.1 steps
// 1–7): resolve the references, render the templates, provision the asset
// ConfigMaps and the model PVC, apply the Services and workloads of every
// role with dependency gating, check the internal endpoint, publish the
// public route and aggregate Ready/Progressing — reporting the Resolved,
// Rendered, Provisioned, WorkloadsApplied, EndpointReady, RouteReady, Ready
// and Progressing conditions in status.
func (r *InferenceServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var isvc aiv1alpha1.InferenceService
	if err := r.Get(ctx, req.NamespacedName, &isvc); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// A service being deleted sheds its rule from the platform's shared catalog
	// route (and the finalizer that guards that removal) before it goes; a
	// published service that is not being deleted makes sure it carries that
	// finalizer. The rule lives in another namespace and is not owned by the
	// service, so the finalizer is what lets the service wait for its removal.
	if isvc.DeletionTimestamp != nil {
		return ctrl.Result{}, r.finalizeCatalogRule(ctx, req, &isvc)
	}
	if err := r.ensureCatalogFinalizer(ctx, &isvc); err != nil {
		return ctrl.Result{}, err
	}
	// Credentials copies recorded in the ledger rotate independently of the
	// rest of the pipeline: a temporarily unresolved or failing service must
	// still keep the copies its retiring workloads mount in sync.
	credSyncErr := r.syncLedgerCredentialCopies(ctx, &isvc)

	resolved, err := r.resolve(ctx, &isvc)
	if err != nil {
		return ctrl.Result{}, err
	}

	desired := isvc.DeepCopy()
	desired.Status.ObservedGeneration = isvc.Generation
	// The audit echo reflects only a fully provisioned state: it is cleared
	// here and filled after every provisioning step succeeds. The role and
	// endpoint echoes follow the same rule — they are filled only after a
	// successful apply (the endpoint by the convergence steps).
	desired.Status.Assets = nil
	desired.Status.Roles = nil
	desired.Status.Endpoint = nil
	setResolvedCondition(&desired.Status.Conditions, resolved)
	setProfileEcho(desired, &isvc, resolved.profile)
	setModelEcho(desired, resolved.model)
	setRuntimeEcho(desired, resolved)
	setCustomizedCondition(&desired.Status.Conditions, desired.Spec.Env)

	// Every status write goes through here. The phase is a summary of the
	// conditions, and this pass has just finished writing them wherever it is
	// about to return from — including the early-return paths further down that
	// set a failure condition and hand the error back. Deriving it at the write
	// rather than at each of those exits is what keeps a failure from reading
	// Pending on a service whose Ready condition no pass has reached yet.
	writeStatus := func() error {
		setInferenceServicePhase(&desired.Status)
		return r.updateStatusIfChanged(ctx, &isvc, desired)
	}

	if !resolved.resolved() {
		setUnresolvedConditions(desired)
		result := unresolvedRequeue(resolved)
		result.RequeueAfter = lineChangeRequeueAfter(result.RequeueAfter, desired.Status.Rollout)
		if credSyncErr != nil && result.RequeueAfter == 0 {
			result.RequeueAfter = credentialsCopyRetryInterval
		}
		return result, writeStatus()
	}

	rendered := renderer.Render(&isvc, resolved.profile, resolved.models, resolved.assets, resolved.runtimes, resolved.gpuResources, resolved.assetSources)
	setRenderedCondition(&desired.Status.Conditions, &rendered)

	rev := revisionHash(resolved.profile, resolved.assets)
	setProfileDriftedCondition(&desired.Status.Conditions, desired.Status.Profile, rev)
	setProfileDeprecatedCondition(&desired.Status.Conditions, resolved.profile)

	// Provision only on a successful render: with Rendered=False the output
	// may still hold unresolved placeholders, which must not be written to
	// asset ConfigMaps.
	res := ctrl.Result{}
	if len(rendered.Errors) == 0 {
		assetStatuses, credEchoes, rbacCleanupPending, err := r.provisionRendered(ctx, &isvc, resolved, &rendered, desired, writeStatus)
		if err != nil {
			return ctrl.Result{}, err
		}
		setManagedRBACCleanupRequeue(&res, rbacCleanupPending)
		desired.Status.Assets = assetStatuses
		// The service-level credentials echo describes the single distinct
		// model; a heterogeneous service reports each role's copy in
		// status.roles[].credentials instead (design §3.3). Filled only on a
		// fully provisioned state: on any earlier path it stays nil.
		if len(credEchoes) == 1 && desired.Status.Model != nil {
			for _, echo := range credEchoes {
				desired.Status.Model.Credentials = echo
			}
		}
		setProvisionedCondition(&desired.Status.Conditions, "", nil)

		// A PD service whose resolved build line differs from the applied one
		// enters a drain → upgrade → restore sequence instead of a normal
		// rollout (design §7.1); the gate restricts this pass to that step.
		// An empty applied line is not proof of a first apply: inspect what is
		// already running before accepting the resolved line as a baseline.
		gate, err := r.prepareLineChangeForReconcile(ctx, &isvc, desired, resolved, &rendered)
		if err != nil {
			return ctrl.Result{}, err
		}
		rolesStatus, applyRes, err := r.applyWorkloadsGated(ctx, desired, resolved.profile, &rendered, resolved.models, resolved.runtimes, credEchoes, gate)
		if err != nil {
			return r.handleWorkloadApplyError(desired, err, writeStatus)
		}
		if err := r.finishLineChange(ctx, &isvc, desired, resolved, &rendered, rolesStatus, applyRes.Updated, len(applyRes.WaitingDependencies) == 0 && len(applyRes.Gated) == 0); err != nil {
			return ctrl.Result{}, err
		}
		desired.Status.Roles = rolesStatus
		setWorkloadsAppliedState(desired, applyRes, rev)
		// The ServiceMonitor could not be applied because the cluster does not
		// serve its CRD: retry on a timer, since no object event announces the
		// later install. A shorter workload-readiness requeue set below still
		// wins — it re-attempts this step sooner.
		if applyRes.ServiceMonitorDeferred && res.RequeueAfter == 0 {
			res.RequeueAfter = serviceMonitorRetryInterval
		}

		// Convergence steps (design §4.1 steps 5-7): endpoint reachability,
		// route publish, and the Ready/Progressing aggregation. Failures here
		// only set their own condition and never block the other aggregates.
		endpoint, err := r.checkEndpoint(ctx, desired, resolved.profile)
		if err != nil {
			return ctrl.Result{}, err
		}
		// A service whose roles are not all ready is polled: kubelet retries a
		// failing start in place, so no owned object necessarily changes and a
		// watch would leave the conditions stale. The same pass collects the
		// stuck Pods' failure details — the real cause lives in their Events,
		// not in the Pod status — for the conditions and the service's Events.
		var problems map[string]*workloadPodProblem
		if !allRolesReady(rolesStatus) || endpoint.Reason == EndpointNotReady {
			problems, err = r.podProblems(ctx, desired)
			if err != nil {
				return ctrl.Result{}, err
			}
			r.recordPodProblems(desired, problems)
			res.RequeueAfter = workloadNotReadyRequeueInterval
		}
		setEndpointReadyCondition(&desired.Status.Conditions, endpoint, problems[endpoint.Role])
		desired.Status.Endpoint = &aiv1alpha1.EndpointStatus{Internal: endpoint.Internal}

		// The catalog rule rewrites the client-facing name to the engine's
		// served model name. A heterogeneous service has no single model echo,
		// but its entries share one spec.model (the family rule), so any
		// distinct model names the served family.
		servedModel := ""
		if distinct := distinctModels(resolved.models); len(distinct) > 0 {
			servedModel = distinct[0].Spec.Model
		}
		route, err := r.checkRoute(ctx, desired, resolved.profile, endpoint, servedModel)
		if err != nil {
			return ctrl.Result{}, err
		}
		setRouteReadyCondition(&desired.Status.Conditions, route)
		// status.endpoint.public is the canonical public address of the
		// published service: the model catalog's shared entry hostname, at
		// which the service's model is selected by route.modelName. The
		// platform's public entry point terminates TLS, so the scheme is fixed
		// to https regardless of the Gateway listener protocol. Derived from
		// the route, never from the listener.
		if route.Reason == "" && r.CatalogHostname != "" {
			desired.Status.Endpoint.Public = "https://" + r.CatalogHostname
		}

		setReconcileConditions(desired, rolesStatus, applyRes.Progressing, problems)
		res.RequeueAfter = lineChangeRequeueAfter(res.RequeueAfter, desired.Status.Rollout)
	} else {
		markRenderFailed(desired, resolved.profile, &res)
	}

	if credSyncErr != nil && res.RequeueAfter == 0 {
		res.RequeueAfter = credentialsCopyRetryInterval
	}
	return res, writeStatus()
}

// setWorkloadsAppliedState reports the apply pass outcome: dependency waits
// and line-change phase gates both leave the revision unadopted until every
// desired Service and workload has actually been written.
func setWorkloadsAppliedState(desired *aiv1alpha1.InferenceService, applyRes *applyResult, rev string) {
	switch {
	case len(applyRes.WaitingDependencies) > 0:
		setWorkloadsAppliedCondition(&desired.Status.Conditions, reasonWaitingForDependencies, fmt.Errorf("waiting for roles: %s", strings.Join(applyRes.WaitingDependencies, ", ")))
	case len(applyRes.Gated) > 0:
		setWorkloadsAppliedCondition(&desired.Status.Conditions, reasonWaitingForLineChange, fmt.Errorf("waiting for line-change phases: %s", strings.Join(applyRes.Gated, ", ")))
	default:
		// Fully applied: adopt the revision and report WorkloadsApplied.
		desired.Status.Profile.Revision = rev
		setWorkloadsAppliedCondition(&desired.Status.Conditions, "", nil)
	}
}

// handleWorkloadApplyError reports a failed apply pass on the WorkloadsApplied
// condition (and on the line-change failure condition when a sequence is
// active), writes the status, and returns the apply error unchanged.
func (r *InferenceServiceReconciler) handleWorkloadApplyError(desired *aiv1alpha1.InferenceService, err error, writeStatus func() error) (ctrl.Result, error) {
	markLineChangeFailed(desired, err)
	var svcErr serviceApplyErr
	if errors.As(err, &svcErr) {
		setWorkloadsAppliedCondition(&desired.Status.Conditions, "ServiceApplyFailed", err)
	} else {
		setWorkloadsAppliedCondition(&desired.Status.Conditions, "WorkloadApplyFailed", err)
	}
	statusErr := writeStatus()
	if statusErr != nil {
		return ctrl.Result{}, statusErr
	}
	return ctrl.Result{}, err
}

// persistCredentialsLedger writes status when provisioning changed the
// credentials ledger, before workloads can mount the new copies: a post-apply
// error return must not lose the binding.
func persistCredentialsLedger(isvc, desired *aiv1alpha1.InferenceService, writeStatus func() error) error {
	if apiequality.Semantic.DeepEqual(isvc.Status.CredentialsCopies, desired.Status.CredentialsCopies) {
		return nil
	}
	return writeStatus()
}

// setManagedRBACCleanupRequeue asks for a retry when a managed RBAC cleanup
// was deferred because old Pods still use the account.
func setManagedRBACCleanupRequeue(res *ctrl.Result, pending bool) {
	if pending && res.RequeueAfter == 0 {
		res.RequeueAfter = managedRBACCleanupRetryInterval
	}
}

// provisionRendered provisions the rendered asset ConfigMaps, the model PVCs
// of every distinct model, the S3 credentials copies and the managed discovery
// RBAC. On failure it records the Provisioned condition reason, writes the
// status through writeStatus and returns the error so the reconcile is
// requeued — the status write must not swallow it. The returned credentials
// echoes are keyed by ModelVersion name; rbacCleanupPending reports that a
// managed RBAC cleanup was deferred because old Pods still use the account.
func (r *InferenceServiceReconciler) provisionRendered(ctx context.Context, isvc *aiv1alpha1.InferenceService, resolved *resolveResult, rendered *renderer.Result, desired *aiv1alpha1.InferenceService, writeStatus func() error) ([]aiv1alpha1.AssetStatus, map[string]*aiv1alpha1.ModelCredentialsStatus, bool, error) {
	assetStatuses, err := r.provisionAssets(ctx, isvc, resolved.profile, rendered, resolved.assetSources)
	if err != nil {
		setProvisionedCondition(&desired.Status.Conditions, "AssetConfigMapFailed", err)
		if statusErr := writeStatus(); statusErr != nil {
			return nil, nil, false, statusErr
		}
		return nil, nil, false, err
	}
	if err := r.provisionModelPVCs(ctx, isvc, resolved.models); err != nil {
		reason := "PVCCreateFailed"
		var idErr *storageIdentityErr
		if errors.As(err, &idErr) {
			reason = "StorageIdentityChanged"
		}
		setProvisionedCondition(&desired.Status.Conditions, reason, err)
		if statusErr := writeStatus(); statusErr != nil {
			return nil, nil, false, statusErr
		}
		return nil, nil, false, err
	}
	credEchoes, ledger, err := r.provisionModelCredentials(ctx, isvc, resolved.models, desired.Status.CredentialsCopies)
	desired.Status.CredentialsCopies = ledger
	if err != nil {
		setProvisionedCondition(&desired.Status.Conditions, "SecretCopyFailed", err)
		if statusErr := writeStatus(); statusErr != nil {
			return nil, nil, false, statusErr
		}
		return nil, nil, false, err
	}
	if err := persistCredentialsLedger(isvc, desired, writeStatus); err != nil {
		return nil, nil, false, err
	}
	rbacCleanupPending, err := r.provisionManagedRBAC(ctx, isvc, desired, resolved.profile, writeStatus)
	if err != nil {
		return nil, nil, false, err
	}
	return assetStatuses, credEchoes, rbacCleanupPending, nil
}

// markRenderFailed records a pass whose render failed: the applied-result
// conditions are removed, Progressing reads Converged, and a slot-bearing
// profile polls its catalog sources — a failed render clears status.assets, so
// no watch maps a corrected slot source back to the service.
func markRenderFailed(desired *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, res *ctrl.Result) {
	// Ready is kept: it reflects the running deployment (design §3.3 "Ready
	// 继续反映当前部署的实际状态"), and Progressing is set to Converged —
	// nothing is being applied.
	meta.RemoveStatusCondition(&desired.Status.Conditions, aiv1alpha1.ConditionProvisioned)
	meta.RemoveStatusCondition(&desired.Status.Conditions, aiv1alpha1.ConditionWorkloadsApplied)
	meta.RemoveStatusCondition(&desired.Status.Conditions, aiv1alpha1.ConditionEndpointReady)
	meta.RemoveStatusCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady)
	if desired.Status.Rollout != nil {
		setLineChangeConditions(desired, nil)
	} else {
		setProgressingCondition(&desired.Status.Conditions, nil, "")
	}
	if hasCatalogSlot(profile) {
		res.RequeueAfter = slotSourceRetryInterval
	}
	res.RequeueAfter = lineChangeRequeueAfter(res.RequeueAfter, desired.Status.Rollout)
}

// hasCatalogSlot reports whether the profile declares an asset whose source is
// resolved per service from the GPU catalog (no explicit configMapRef).
func hasCatalogSlot(profile *aiv1alpha1.InferenceRuntimeProfile) bool {
	return slices.ContainsFunc(profile.Spec.Assets, func(a aiv1alpha1.Asset) bool {
		return a.ConfigMapRef == nil
	})
}

// unresolvedRequeue is the requeue of a service that does not resolve. A
// missing catalog slot source is polled: the pass cleared status.assets, which
// drops the source-status index entry, so a recreated source ConfigMap is
// attributable to no service and no watch can requeue it. A missing declared
// ServiceAccount is polled for the same reason — nothing this controller
// watches changes when the account is created. Every other unresolved failure
// is re-checked by its own object's watch and needs no timer.
// setUnresolvedConditions clears the conditions that need resolved references
// and stops normal aggregates; an active line-change sequence keeps its own
// conditions across a transient resolve failure.
func setUnresolvedConditions(desired *aiv1alpha1.InferenceService) {
	// A stale Rendered from a previous spec must not persist, and the
	// convergence conditions whose checks need the resolved references
	// (endpoint role, route profile) cannot be verified — they are removed
	// alongside the Status.Endpoint echo (line 104). Ready is kept: it
	// reflects the running deployment (design §3.3).
	meta.RemoveStatusCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRendered)
	meta.RemoveStatusCondition(&desired.Status.Conditions, aiv1alpha1.ConditionProvisioned)
	meta.RemoveStatusCondition(&desired.Status.Conditions, aiv1alpha1.ConditionWorkloadsApplied)
	meta.RemoveStatusCondition(&desired.Status.Conditions, aiv1alpha1.ConditionEndpointReady)
	meta.RemoveStatusCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady)
	// Nothing is being applied: a stale True/Rollout must not linger —
	// unless a line-change sequence is active, whose conditions and poll
	// must survive a transient resolve failure.
	if desired.Status.Rollout != nil {
		setLineChangeConditions(desired, nil)
		return
	}
	setProgressingCondition(&desired.Status.Conditions, nil, "")
}

func unresolvedRequeue(rr *resolveResult) ctrl.Result {
	if rr.slotSourceMissing {
		return ctrl.Result{RequeueAfter: slotSourceRetryInterval}
	}
	if rr.serviceAccountMissing {
		return ctrl.Result{RequeueAfter: slotSourceRetryInterval}
	}
	return ctrl.Result{}
}

// finalizeCatalogRule removes the catalog finalizer from a service that is
// being deleted, after rebuilding the platform's shared catalog surfaces from
// the services that remain. The shared surfaces live in another namespace and
// are not owned by the service, so their rules are rewritten explicitly here;
// the other catalog objects cascade through their ownerRef. The guard is on the
// finalizer's presence, not on spec.route — a service that was published and
// later had its router cleared still contributes rules to remove, and the
// finalizer is only ever added while the service is being reconciled as
// published. A service without the finalizer has nothing to shed, so deletion
// proceeds immediately.
func (r *InferenceServiceReconciler) finalizeCatalogRule(ctx context.Context, req ctrl.Request, isvc *aiv1alpha1.InferenceService) error {
	if !slices.Contains(isvc.Finalizers, inferenceServiceCatalogFinalizer) {
		return nil
	}
	if err := r.syncSharedCatalogRoutes(ctx); err != nil {
		return err
	}
	// Re-fetch for a fresh resourceVersion before mutating finalizers: any
	// status write during the delete reconcile bumped it, so a stale Update
	// would 409-conflict and force a retry reconcile.
	fresh := &aiv1alpha1.InferenceService{}
	if err := r.Get(ctx, req.NamespacedName, fresh); err != nil {
		return client.IgnoreNotFound(err)
	}
	fresh.Finalizers = slices.DeleteFunc(fresh.Finalizers, func(f string) bool {
		return f == inferenceServiceCatalogFinalizer
	})
	return r.Update(ctx, fresh)
}

// ensureCatalogFinalizer adds the catalog finalizer to a published service that
// does not already carry it, so its rule survives the service's deletion until
// it is shed. A service that is not published — or already carries the
// finalizer — is left untouched: the finalizer is added only for the published
// state, and a missing one means nothing needs guarding.
func (r *InferenceServiceReconciler) ensureCatalogFinalizer(ctx context.Context, isvc *aiv1alpha1.InferenceService) error {
	if slices.Contains(isvc.Finalizers, inferenceServiceCatalogFinalizer) || !isvc.Spec.Route.Published() {
		return nil
	}
	// Patch, not Update: the finalizer is the only field this call means to
	// change. The patch carries the resourceVersion we read (optimistic lock)
	// because a merge patch spells out the whole finalizers list as we saw it:
	// without the lock, a finalizer another controller adds after our read
	// would be silently dropped by this write. With it, such a write 409s and
	// this reconcile retries against a fresh read.
	patch := client.MergeFromWithOptions(isvc.DeepCopy(), client.MergeFromWithOptimisticLock{})
	isvc.Finalizers = append(isvc.Finalizers, inferenceServiceCatalogFinalizer)
	return r.Patch(ctx, isvc, patch)
}

// setProfileEcho fills the profile status echo from the resolved profile. A
// resolved profile sets the echo, keeping the last adopted revision of the
// same profile: ProfileDrifted compares the current hash against it while
// changed profile content is not yet adopted, and a different profile has no
// baseline revision. With no resolved profile a switched reference is cleared,
// while a same-name reference keeps its echo — including the adopted revision,
// the drift baseline that must survive the profile's deletion and recreation.
func setProfileEcho(desired, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile) {
	if profile != nil {
		desired.Status.Profile = &aiv1alpha1.ProfileStatus{Name: profile.Name}
		if isvc.Status.Profile != nil && isvc.Status.Profile.Name == profile.Name {
			desired.Status.Profile.Revision = isvc.Status.Profile.Revision
		}
		return
	}
	if isvc.Status.Profile != nil && isvc.Status.Profile.Name != isvc.Spec.ProfileRef {
		desired.Status.Profile = nil
	}
}

// setModelEcho fills the model status echo from the resolved model version.
func setModelEcho(desired *aiv1alpha1.InferenceService, model *aiv1alpha1.ModelVersion) {
	if model != nil {
		desired.Status.Model = &aiv1alpha1.ModelStatus{Name: model.Spec.Model, Version: model.Spec.Version}
		return
	}
	desired.Status.Model = nil
}

// setRuntimeEcho fills the runtime status echo from the resolved runtime: the
// profile's engine is echoed whenever a profile resolved, while the catalog
// build and its image are echoed only when every GPU role agreed on one build
// (heterogeneous roles carry their image in status.roles instead). With no
// resolved profile the echo is cleared.
func setRuntimeEcho(desired *aiv1alpha1.InferenceService, rr *resolveResult) {
	if rr.profile == nil {
		desired.Status.Runtime = nil
		return
	}
	echo := &aiv1alpha1.RuntimeStatus{Engine: rr.profile.Spec.Engine.Name}
	if rr.build != nil {
		echo.Build = rr.buildID
		echo.Image = rr.build.Image
	}
	desired.Status.Runtime = echo
}

// updateStatusIfChanged writes the desired status only when it differs from
// the observed one.
func (r *InferenceServiceReconciler) updateStatusIfChanged(ctx context.Context, isvc *aiv1alpha1.InferenceService, desired *aiv1alpha1.InferenceService) error {
	if !apiequality.Semantic.DeepEqual(isvc.Status, desired.Status) {
		return r.Status().Update(ctx, desired)
	}
	return nil
}

// SetupWithManager registers the InferenceService watch and the ModelVersion,
// InferenceRuntimeProfile and source-ConfigMap watches. The source-ConfigMap
// map lists through the shared cache indexes, except for the GPU catalog,
// whose change re-runs every service.
func (r *InferenceServiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder("inferenceservice-controller")
	}
	if err := registerSharedIndexes(mgr); err != nil {
		return err
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&aiv1alpha1.InferenceService{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&corev1.Secret{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{})
	if ServiceMonitorAvailable(mgr.GetRESTMapper()) {
		// Owns() starts an informer on the kind: registering it where the CRD
		// is not served would abort controller startup — the very failure the
		// ServiceMonitorAvailable degradation exists to avoid. This probe only
		// decides the ownership watch; applyServiceMonitor probes on every pass,
		// so a monitor for a CRD installed later is still created — it simply
		// does not get the watch, since an informer cannot be registered after
		// the manager started.
		b = b.Owns(&monitoringv1.ServiceMonitor{})
	}
	if r.AgentRouterAvailable {
		// Same rule as above for the Agent Router catalog objects: with the
		// CRDs served, their status writes (and external edits or deletions)
		// must re-run the acceptance check of the owning service.
		b = b.Owns(&gatewayv1.ReferenceGrant{}).
			Owns(&aigwv1beta1.AIServiceBackend{}).
			Owns(&egv1alpha1.Backend{}).
			Watches(&aigwv1beta1.AIGatewayRoute{},
				handler.EnqueueRequestsFromMapFunc(r.enqueueForSharedCatalogRoute)).
			Watches(&gatewayv1.HTTPRoute{},
				handler.EnqueueRequestsFromMapFunc(r.enqueueForOpenAIPathsRoute)).
			Watches(&aigwv1beta1.AIServiceBackend{},
				handler.EnqueueRequestsFromMapFunc(r.enqueueForOwnedCatalogObject)).
			Watches(&egv1alpha1.Backend{},
				handler.EnqueueRequestsFromMapFunc(r.enqueueForOwnedCatalogObject))
	}
	return b.
		Watches(&aiv1alpha1.ModelVersion{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueReferencingServices)).
		Watches(&aiv1alpha1.InferenceRuntimeProfile{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueReferencingServices)).
		Watches(&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueForSourceConfigMap)).
		Watches(&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueForSourceCredentialsSecret)).
		Watches(&leaderworkersetv1.LeaderWorkerSet{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueForOwnedLWS)).
		// Metadata-only: the handler needs nothing but the CRD's name, and
		// caching every CRD's full OpenAPI schema would be a large, pointless
		// heap cost (the prometheus-operator CRDs alone are megabytes).
		WatchesMetadata(&apiextensionsv1.CustomResourceDefinition{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueForServiceMonitorCRD)).
		Complete(r)
}

// enqueueForServiceMonitorCRD maps the ServiceMonitor CRD's creation or
// deletion to every InferenceService. Monitors are applied per pass, so an
// install (or a reinstall after a removal) that lands after startup must
// re-run them — the retry timer alone would leave a reinstall waiting until it
// next fires.
func (r *InferenceServiceReconciler) enqueueForServiceMonitorCRD(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetName() != serviceMonitorCRDName {
		return nil
	}
	var list aiv1alpha1.InferenceServiceList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: list.Items[i].Namespace,
			Name:      list.Items[i].Name,
		}})
	}
	return requests
}

// enqueueReferencingServices maps a ModelVersion or InferenceRuntimeProfile
// to the services referencing it through the matching cache index.
func (r *InferenceServiceReconciler) enqueueReferencingServices(ctx context.Context, obj client.Object) []reconcile.Request {
	var ref, indexKey string
	switch o := obj.(type) {
	case *aiv1alpha1.ModelVersion:
		ref, indexKey = o.Name, modelRefsIndexKey
	case *aiv1alpha1.InferenceRuntimeProfile:
		ref, indexKey = o.Name, profileRefIndexKey
	default:
		return nil
	}
	return r.referencingServices(ctx, indexKey, ref)
}

// enqueueForOwnedCatalogObject maps a catalog object (Backend,
// AIServiceBackend or AIGatewayRoute) to its owning InferenceService, so a
// status write from the Agent Router controller re-runs the acceptance check.
func (r *InferenceServiceReconciler) enqueueForOwnedCatalogObject(_ context.Context, obj client.Object) []reconcile.Request {
	if owner := metav1.GetControllerOf(obj); owner != nil && isInferenceServiceOwner(owner) {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: owner.Name}}}
	}
	return nil
}

// enqueueForSharedCatalogRoute maps a change to one of the platform's shared
// catalog routes to every service attached to that route, whose rule lives in
// it and must be re-reconciled when the route is edited or its acceptance
// changes. Only the two known routes in GatewayNamespace are meaningful; any
// other AIGatewayRoute is left to the owning controller (the per-service
// routes the previous design created are gone, but the CRD still allows
// arbitrary routes in the cluster).
func (r *InferenceServiceReconciler) enqueueForSharedCatalogRoute(ctx context.Context, obj client.Object) []reconcile.Request {
	route := obj.(*aigwv1beta1.AIGatewayRoute)
	if route.Namespace != r.GatewayNamespace {
		return nil
	}
	switch aiv1alpha1.AIGatewayRouterName(route.Name) {
	case aiv1alpha1.AIGatewayRouterPublic, aiv1alpha1.AIGatewayRouterPrivate:
		return r.enqueueForCatalogRoute(ctx, aiv1alpha1.AIGatewayRouterName(route.Name))
	default:
		return nil
	}
}

// enqueueForOpenAIPathsRoute maps a change to one of the shared OpenAI-paths
// HTTPRoutes to every service attached to the paired catalog route: the route's
// rules are rebuilt from those services, and its acceptance is part of their
// RouteReady. Any other HTTPRoute is left alone.
func (r *InferenceServiceReconciler) enqueueForOpenAIPathsRoute(ctx context.Context, obj client.Object) []reconcile.Request {
	route := obj.(*gatewayv1.HTTPRoute)
	if route.Namespace != r.GatewayNamespace {
		return nil
	}
	switch route.Name {
	case openAIPathsRouteName(aiv1alpha1.AIGatewayRouterPublic):
		return r.enqueueForCatalogRoute(ctx, aiv1alpha1.AIGatewayRouterPublic)
	case openAIPathsRouteName(aiv1alpha1.AIGatewayRouterPrivate):
		return r.enqueueForCatalogRoute(ctx, aiv1alpha1.AIGatewayRouterPrivate)
	default:
		return nil
	}
}

// enqueueForCatalogRoute lists the services publishing to one catalog route
// through the cache index and maps them to reconcile requests.
func (r *InferenceServiceReconciler) enqueueForCatalogRoute(ctx context.Context, routeName aiv1alpha1.AIGatewayRouterName) []reconcile.Request {
	var reqs []reconcile.Request
	var list aiv1alpha1.InferenceServiceList
	if err := r.List(ctx, &list, client.MatchingFields{aigatewayRouterIndexKey: string(routeName)}); err != nil {
		return nil
	}
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
	}
	return reqs
}

// enqueueForSourceConfigMap maps a ConfigMap in cubestack-system to the
// services it feeds. The GPU catalog changes what every service can resolve —
// images and entrypoint sources — so its change re-runs all of them; D12 keeps
// unaffected services from rolling because their rendered hashes do not
// change. Any other ConfigMap maps to the services whose status records it as
// an asset source (catalog-resolved entrypoints included) plus the services
// whose profile references it as an asset source; the two lookups are merged
// and deduplicated. Unrelated ConfigMaps short-circuit cheaply.
func (r *InferenceServiceReconciler) enqueueForSourceConfigMap(ctx context.Context, obj client.Object) []reconcile.Request {
	cm := obj.(*corev1.ConfigMap)
	if cm.Namespace != systemNamespace {
		return nil
	}
	if cm.Name == gpuCatalogName {
		var list aiv1alpha1.InferenceServiceList
		if err := r.List(ctx, &list); err != nil {
			return nil
		}
		requests := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: list.Items[i].Namespace,
				Name:      list.Items[i].Name,
			}})
		}
		return requests
	}
	requests := r.referencingServices(ctx, assetSourceStatusIndexKey, cm.Name)
	irpList := &aiv1alpha1.InferenceRuntimeProfileList{}
	if err := r.List(ctx, irpList, client.MatchingFields{assetConfigMapRefIndexKey: cm.Name}); err != nil {
		// A failed profile lookup keeps the status-index hits: the service's own
		// record of the source is enough to re-run it.
		return requests
	}
	seen := make(map[types.NamespacedName]struct{}, len(requests))
	for _, req := range requests {
		seen[req.NamespacedName] = struct{}{}
	}
	for i := range irpList.Items {
		for _, req := range r.referencingServices(ctx, profileRefIndexKey, irpList.Items[i].Name) {
			if _, ok := seen[req.NamespacedName]; ok {
				continue
			}
			seen[req.NamespacedName] = struct{}{}
			requests = append(requests, req)
		}
	}
	return requests
}

// enqueueForSourceCredentialsSecret maps a Secret in cubestack-system to the
// services whose credentials copies reference it: rotating the source Secret
// re-syncs the credentials copies (design §3.1). The ledger index reaches
// services whose copy is retired (its model left spec.modelRefs), and the
// ModelVersion/modelRefs path covers services whose ledger has not landed yet.
// Unrelated Secrets short-circuit cheaply.
func (r *InferenceServiceReconciler) enqueueForSourceCredentialsSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	secret := obj.(*corev1.Secret)
	if secret.Namespace != systemNamespace {
		return nil
	}
	reqs := r.referencingServices(ctx, credentialsCopySourceIndexKey, secret.Name)
	seen := make(map[types.NamespacedName]bool, len(reqs))
	for _, req := range reqs {
		seen[req.NamespacedName] = true
	}
	mvList := &aiv1alpha1.ModelVersionList{}
	if err := r.List(ctx, mvList, client.MatchingFields{credentialsRefIndexKey: secret.Name}); err != nil {
		// A failed ModelVersion index lookup drops that path; the ledger path
		// above may still have matched.
		return reqs
	}
	for _, mv := range mvList.Items {
		for _, req := range r.referencingServices(ctx, modelRefsIndexKey, mv.Name) {
			if seen[req.NamespacedName] {
				continue
			}
			seen[req.NamespacedName] = true
			reqs = append(reqs, req)
		}
	}
	return reqs
}

// enqueueForOwnedLWS maps a LeaderWorkerSet to the InferenceService owning it.
func (r *InferenceServiceReconciler) enqueueForOwnedLWS(ctx context.Context, obj client.Object) []reconcile.Request {
	lws := obj.(*leaderworkersetv1.LeaderWorkerSet)
	if owner := metav1.GetControllerOf(lws); owner != nil && isInferenceServiceOwner(owner) {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: lws.Namespace, Name: owner.Name}}}
	}
	return nil
}

// isInferenceServiceOwner reports whether the owner reference points at an
// InferenceService of this API group — the Kind alone is not enough: a
// controller owner of the same Kind from another group must not be treated as
// one of our services.
func isInferenceServiceOwner(owner *metav1.OwnerReference) bool {
	return owner.Kind == inferenceServiceKind && owner.APIVersion == aiv1alpha1.GroupVersion.String()
}

// referencingServices lists the InferenceServices whose spec field (via the
// given cache index) points at ref.
func (r *InferenceServiceReconciler) referencingServices(ctx context.Context, indexKey, ref string) []reconcile.Request {
	list := &aiv1alpha1.InferenceServiceList{}
	if err := r.List(ctx, list, client.MatchingFields{indexKey: ref}); err != nil {
		// A failed index lookup drops the event; the service is still
		// refreshed on its next reconcile.
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, isvc := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: isvc.Namespace, Name: isvc.Name}})
	}
	return reqs
}

// deprecatedLabelKey marks an InferenceRuntimeProfile as deprecated; services
// referencing one report the ProfileDeprecated warning condition.
const deprecatedLabelKey = "ai.cubestack.io/deprecated"

// inferenceServiceKind is the Kind of the owner-reference lookups of the
// owned-resource watches (LWS and the Agent Router catalog objects).
const inferenceServiceKind = "InferenceService"

// setRenderedCondition sets the Rendered condition from the render outcome.
// The reason is the first failure; the message aggregates all failures.
func setRenderedCondition(conditions *[]metav1.Condition, rendered *renderer.Result) {
	if len(rendered.Errors) == 0 {
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type:    aiv1alpha1.ConditionRendered,
			Status:  metav1.ConditionTrue,
			Reason:  "Rendered",
			Message: "Overrides are valid and all templates render",
		})
		return
	}
	msgs := make([]string, 0, len(rendered.Errors))
	for _, e := range rendered.Errors {
		msgs = append(msgs, e.Msg)
	}
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:    aiv1alpha1.ConditionRendered,
		Status:  metav1.ConditionFalse,
		Reason:  string(rendered.Errors[0].Reason),
		Message: strings.Join(msgs, "; "),
	})
}

// setProfileDeprecatedCondition sets the ProfileDeprecated warning condition
// from the profile's deprecated label.
func setProfileDeprecatedCondition(conditions *[]metav1.Condition, profile *aiv1alpha1.InferenceRuntimeProfile) {
	if _, ok := profile.Labels[deprecatedLabelKey]; ok {
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type:    aiv1alpha1.ConditionProfileDeprecated,
			Status:  metav1.ConditionTrue,
			Reason:  "Deprecated",
			Message: "The referenced profile is deprecated; migrate to a newer profile",
		})
		return
	}
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:    aiv1alpha1.ConditionProfileDeprecated,
		Status:  metav1.ConditionFalse,
		Reason:  "NotDeprecated",
		Message: "The referenced profile is not deprecated",
	})
}

// customizedMessageLimit bounds the Customized condition message well below
// the CRD's 32768-character limit for metav1.Condition.Message. spec.env allows
// 64 entries with 256-character names, so an unbounded list would make every
// status update fail validation.
const customizedMessageLimit = 8192

// setCustomizedCondition reports whether spec.env carries user overrides
// outside the profile. It is a warning, never a phase input. The message is a
// bounded summary; the full environment reaches the rendered workload.
func setCustomizedCondition(conditions *[]metav1.Condition, env []aiv1alpha1.UserEnvVar) {
	if len(env) == 0 {
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type:    aiv1alpha1.ConditionCustomized,
			Status:  metav1.ConditionFalse,
			Reason:  "NoUserEnvironment",
			Message: "No user environment overrides",
		})
		return
	}
	entries := make([]string, 0, len(env))
	for _, e := range env {
		roles := append([]string(nil), e.Roles...)
		slices.Sort(roles)
		entries = append(entries, fmt.Sprintf("%s (%s)", e.Name, strings.Join(roles, ", ")))
	}
	slices.Sort(entries)
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:    aiv1alpha1.ConditionCustomized,
		Status:  metav1.ConditionTrue,
		Reason:  "UserEnvironment",
		Message: boundedCustomizedMessage(entries),
	})
}

// boundedCustomizedMessage joins the sorted entries under the platform limit
// and appends the number of omitted entries. A single entry longer than the
// limit is summarized without its detail.
func boundedCustomizedMessage(entries []string) string {
	const prefix = "User environment overrides: "

	var b strings.Builder
	b.WriteString(prefix)
	kept := 0
	for _, entry := range entries {
		separator := ""
		if kept > 0 {
			separator = "; "
		}
		omitted := len(entries) - kept - 1
		suffix := ""
		if omitted > 0 {
			suffix = fmt.Sprintf("; and %d more", omitted)
		}
		if b.Len()+len(separator)+len(entry)+len(suffix) > customizedMessageLimit {
			break
		}
		b.WriteString(separator)
		b.WriteString(entry)
		kept++
	}
	if kept == 0 {
		return prefix + fmt.Sprintf("%d env entries (too long to list)", len(entries))
	}
	if omitted := len(entries) - kept; omitted > 0 {
		fmt.Fprintf(&b, "; and %d more", omitted)
	}
	return b.String()
}

// setProfileDriftedCondition sets the ProfileDrifted warning condition: the
// current profile content hash differs from the revision of the last adopted
// render. Phase 1 adopts on every successful render, so drift fires when the
// profile content changed but the new content was not adopted (render failed);
// the baseline semantics become meaningful once applies land (Phase 3).
func setProfileDriftedCondition(conditions *[]metav1.Condition, stored *aiv1alpha1.ProfileStatus, currentHash string) {
	if stored == nil || stored.Revision == "" || stored.Revision == currentHash {
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type:    aiv1alpha1.ConditionProfileDrifted,
			Status:  metav1.ConditionFalse,
			Reason:  "Current",
			Message: "Profile content hash matches the last adopted revision",
		})
		return
	}
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:    aiv1alpha1.ConditionProfileDrifted,
		Status:  metav1.ConditionTrue,
		Reason:  "ProfileRecreated",
		Message: fmt.Sprintf("Profile content hash %s differs from the last adopted revision %s; the profile may have been recreated", currentHash, stored.Revision),
	})
}

// setWorkloadsAppliedCondition sets the WorkloadsApplied condition from the
// apply outcome: True when every Service and workload is written to the
// desired version; False with the matching reason otherwise. A gate-wait for
// a not-yet-ready dependency uses WaitingForDependencies.
func setWorkloadsAppliedCondition(conditions *[]metav1.Condition, reason string, applyErr error) {
	if applyErr == nil {
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type:    aiv1alpha1.ConditionWorkloadsApplied,
			Status:  metav1.ConditionTrue,
			Reason:  "WorkloadsApplied",
			Message: "Services and workloads are applied to the desired version",
		})
		return
	}
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:    aiv1alpha1.ConditionWorkloadsApplied,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: applyErr.Error(),
	})
}

// revisionHash computes the profile revision: the combined hash of the profile
// spec and the asset source contents (design §3.3). json.Marshal of map values
// sorts keys, keeping the hash deterministic.
func revisionHash(profile *aiv1alpha1.InferenceRuntimeProfile, assets map[string]map[string]string) string {
	h := sha256.New()
	h.Write([]byte("profile:"))
	h.Write(mustJSON(profile.Spec))
	names := make([]string, 0, len(assets))
	for name := range assets {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		_, _ = fmt.Fprintf(h, "|asset:%s=%s", name, mustJSON(assets[name]))
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil))
}

// mustJSON marshals v; marshaling the API structs cannot fail.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
