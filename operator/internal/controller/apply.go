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
	"time"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/internal/renderer"
)

// applyResult reports the apply-phase outcome.
type applyResult struct {
	// WaitingDependencies lists the roles whose creation is gated on a
	// not-yet-ready dependency (WorkloadsApplied=False, WaitingForDependencies).
	WaitingDependencies []string
	// Gated lists the roles whose desired Services/workloads are deferred by
	// an active line-change phase gate (WorkloadsApplied=False,
	// WaitingForLineChange). Kept separate from WaitingDependencies because
	// the phase gate, not a dependency, is holding them.
	Gated []string
	// Progressing describes what the apply phase did this reconcile
	// ("" when nothing was applied); the aggregate step turns it into the
	// Progressing condition.
	Progressing ProgressingReason
	// ServiceMonitorDeferred reports that the ServiceMonitor was skipped
	// because the cluster does not serve its CRD (yet). The caller retries the
	// pass so an install that lands after startup heals without a restart.
	ServiceMonitorDeferred bool
	// Updated lists the roles whose Service or workload this pass changed.
	// The line-change sequence uses it to tell an adopting pass (spec just
	// written) from a settled one.
	Updated map[string]bool
}

// serviceMonitorRetryInterval is how often a pass that could not probe the
// ServiceMonitor CRD is retried. It is deliberately longer than the
// workload-readiness poll: a missing prometheus install is a configuration
// state, not a transient rollout.
const serviceMonitorRetryInterval = 5 * time.Minute

// setProgressing records what the apply loop did this reconcile, keeping the
// most significant reason when multiple roles acted: a template change
// (Rollout) dominates a replicas-only change (Scaling), which dominates
// creation or dependency-waiting (Reconciling).
func setProgressing(res *applyResult, reason ProgressingReason) {
	if res.Progressing == ProgressingRollout || reason == ProgressingRollout {
		res.Progressing = ProgressingRollout
		return
	}
	if res.Progressing == ProgressingScaling || reason == ProgressingScaling {
		res.Progressing = ProgressingScaling
		return
	}
	res.Progressing = ProgressingReconciling
}

// serviceApplyErr marks an error from the Service apply step so the caller
// can report ServiceApplyFailed instead of WorkloadApplyFailed.
type serviceApplyErr struct{ err error }

func (e serviceApplyErr) Error() string { return e.err.Error() }
func (e serviceApplyErr) Unwrap() error { return e.err }

// applyWorkloads creates or updates the Services and workloads of every role
// in dependency order with ready gating for creation (design §4.3), decides
// create/rollout/scale/skip via the template-hash (design §5.1), and deletes
// no-longer-desired resources. runtimes is the resolved per-role runtime the
// workloads consume (vendor for the GPU resource and image, GPU type for the
// status echo). A non-nil gate restricts this pass to a line-change step: it
// may override the endpoint's desired replicas to zero, and a skipped role
// still reports its status so the sequence keeps observing it.
func (r *InferenceServiceReconciler) applyWorkloadsGated(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, rendered *renderer.Result, models map[string]*aiv1alpha1.ModelVersion, runtimes map[string]renderer.RoleRuntime, credEchoes map[string]*aiv1alpha1.ModelCredentialsStatus, gate *applyGate) ([]aiv1alpha1.RoleStatus, *applyResult, error) {
	multiModel := len(distinctModels(models)) > 1
	order, err := topoOrder(profile.Spec.Roles, profile.Spec.Endpoint.Role)
	if err != nil {
		return nil, nil, err
	}

	rolesByName := make(map[string]*aiv1alpha1.Role, len(profile.Spec.Roles))
	renderedByName := make(map[string]*renderer.RenderedRole, len(rendered.Roles))
	for i := range profile.Spec.Roles {
		rolesByName[profile.Spec.Roles[i].Name] = &profile.Spec.Roles[i]
	}
	for i := range rendered.Roles {
		renderedByName[rendered.Roles[i].Name] = &rendered.Roles[i]
	}

	res := &applyResult{Updated: map[string]bool{}}
	desiredPrefixes := make(map[string]bool, 2*len(profile.Spec.Roles))
	desiredKinds := make(map[string]aiv1alpha1.WorkloadKind, len(profile.Spec.Roles))
	statuses := make([]aiv1alpha1.RoleStatus, 0, len(order))
	for _, name := range order {
		role := rolesByName[name]
		rr := renderedByName[name]
		if rr == nil {
			// The renderer always emits one RenderedRole per profile role, but
			// a nil entry must surface as a visible error instead of panicking
			// the controller process on the dereference below.
			return statuses, nil, fmt.Errorf("rendered result is missing role %q", name)
		}
		rt := runtimes[name]
		modelName := ""
		var roleCreds *aiv1alpha1.ModelCredentialsStatus
		if m := models[role.Name]; m != nil {
			modelName = m.Name
			roleCreds = credEchoes[m.Name]
		}
		prefix := fmt.Sprintf("%s-%s", isvc.Name, role.Name)
		desiredPrefixes[prefix] = true
		desiredKinds[prefix] = role.Workload.Kind
		if role.Service != nil && role.Service.Headless != nil && *role.Service.Headless {
			desiredPrefixes[prefix+"-hl"] = true
		}

		// The gate may hold a role's replicas or skip it entirely; the status
		// echo and readiness below must reflect the effective shape.
		effective := *rr
		gatedByPhase := false
		if gate != nil {
			if replicas, ok := gate.replicas[role.Name]; ok {
				effective.Replicas = replicas
				if replicas != rr.Replicas {
					gatedByPhase = true
				}
			}
			if gate.onlyRole != "" && role.Name != gate.onlyRole {
				res.Gated = append(res.Gated, role.Name)
				existing, err := r.getWorkload(ctx, isvc, role)
				if err != nil && !apierrors.IsNotFound(err) {
					return statuses, nil, err
				}
				ready, err := r.roleReady(ctx, isvc, role, effective.Replicas, models[role.Name], multiModel)
				if err != nil {
					return statuses, nil, err
				}
				statuses = append(statuses, roleStatus(role, &effective, isvc, existing, ready, rt, modelName, roleCreds))
				continue
			}
		}

		line, err := r.serviceLineForApply(ctx, isvc, role, rt.Line, gate)
		if err != nil {
			return statuses, nil, err
		}
		if err := r.applyService(ctx, isvc, role, line); err != nil {
			return statuses, nil, serviceApplyErr{err}
		}

		existing, updated, waiting, gated, progressing, err := r.applyRoleWorkload(ctx, isvc, profile, role, &effective, rendered, models, multiModel, runtimes, rolesByName, renderedByName, gate)
		if err != nil {
			return statuses, nil, err
		}
		if updated {
			res.Updated[role.Name] = true
		}
		if gatedByPhase {
			res.Gated = append(res.Gated, role.Name)
		}
		if waiting {
			res.WaitingDependencies = append(res.WaitingDependencies, role.Name)
		}
		if progressing != "" {
			setProgressing(res, progressing)
		}
		if gated {
			statuses = append(statuses, roleStatus(role, &effective, isvc, nil, false, rt, modelName, roleCreds))
			continue
		}

		ready, err := r.roleReady(ctx, isvc, role, effective.Replicas, models[role.Name], multiModel)
		if err != nil {
			return statuses, nil, err
		}
		statuses = append(statuses, roleStatus(role, &effective, isvc, existing, ready, rt, modelName, roleCreds))
	}

	deferred, err := r.applyServiceMonitor(ctx, isvc, profile)
	if err != nil {
		return statuses, nil, err
	}
	res.ServiceMonitorDeferred = deferred
	if err := r.cleanupOrphanWorkloads(ctx, isvc, desiredPrefixes, desiredKinds); err != nil {
		return statuses, nil, err
	}
	return statuses, res, nil
}

// workloadWithoutTemplateChange returns desired with the existing workload's
// Pod template kept. Used when the combined template hash is unchanged so a
// diagnostic annotation difference (the overrides hash) cannot make
// .spec.template differ and trigger an unwanted rollout.
func workloadWithoutTemplateChange(existing, desired client.Object) client.Object {
	out := desired.DeepCopyObject().(client.Object)
	switch d := out.(type) {
	case *appsv1.Deployment:
		if e, ok := existing.(*appsv1.Deployment); ok {
			d.Spec.Template = *e.Spec.Template.DeepCopy()
		}
	case *leaderworkersetv1.LeaderWorkerSet:
		if e, ok := existing.(*leaderworkersetv1.LeaderWorkerSet); ok {
			d.Spec.LeaderWorkerTemplate.WorkerTemplate = *e.Spec.LeaderWorkerTemplate.WorkerTemplate.DeepCopy()
		}
	}
	return out
}

// applyServiceMonitor creates or updates the ServiceMonitor scraping this
// service's role Services. It is monitoring infrastructure rather than part of
// the service, so a cluster without the prometheus-operator CRDs skips it (see
// ServiceMonitorAvailable) instead of failing the apply on an unknown kind.
// The CRD is probed on every pass, not snapshotted at startup: the manager's
// REST mapper re-discovers a missing kind, so an install that lands later is
// picked up without an operator restart. deferred reports the skipped pass so
// the caller can schedule a retry. A nil mapper means the reconciler was not
// wired for optional-CRD resources: skip without scheduling a retry.
//
// The mapper caches positive mappings and only re-discovers on a miss, so a
// CRD removed while the operator runs can keep passing the probe while the API
// answers NotFound. That is the dependency disappearing, not a service
// failure: treat it as deferred too instead of aborting the whole apply.
func (r *InferenceServiceReconciler) applyServiceMonitor(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile) (deferred bool, err error) {
	if r.RESTMapper == nil {
		return false, nil
	}
	if !ServiceMonitorAvailable(r.RESTMapper) {
		return true, nil
	}
	err = r.applyResource(ctx, isvc, desiredServiceMonitor(isvc, profile, r.Scheme))
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

// applyService creates or updates the role's Service <isvc>-<role>, plus the
// headless Service <isvc>-<role>-hl when the role declares one. Roles without
// a service declaration get no Service (design §4.3: Service per role that
// declares one; ports are the profile author's responsibility). line is the
// role's resolved engine build line, labelled on the cluster Service for
// discovery pairing.
func (r *InferenceServiceReconciler) applyService(ctx context.Context, isvc *aiv1alpha1.InferenceService, role *aiv1alpha1.Role, line string) error {
	if role.Service == nil {
		return nil
	}
	desired := []*corev1.Service{desiredService(isvc, role, line, r.Scheme)}
	if role.Service.Headless != nil && *role.Service.Headless {
		desired = append(desired, desiredHeadlessService(isvc, role, r.Scheme))
	}
	for _, svc := range desired {
		if err := r.applyResource(ctx, isvc, svc); err != nil {
			return err
		}
	}
	return nil
}

// serviceLineForApply returns the engine-version label line for one role's
// Service. During a gated line-change phase the Service keeps advertising the
// line its Pods actually run: the endpoint is held at zero and a backend may
// still be waiting on dependencies, so labelling the target line early would
// misdirect discovery pairing. The target line is written once the gate
// clears (Restoring).
func (r *InferenceServiceReconciler) serviceLineForApply(ctx context.Context, isvc *aiv1alpha1.InferenceService, role *aiv1alpha1.Role, target string, gate *applyGate) (string, error) {
	if gate == nil || target == "" {
		return target, nil
	}
	if line := isvc.Status.AppliedEngineVersion; line != "" {
		return line, nil
	}
	if role.Service == nil {
		return "", nil
	}
	svc := &corev1.Service{}
	err := r.Get(ctx, client.ObjectKey{Name: fmt.Sprintf("%s-%s", isvc.Name, role.Name), Namespace: isvc.Namespace}, svc)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return svc.Labels[engineVersionLabelKey], nil
}

// applyResource creates or updates one generated resource: a same-name
// resource not owned by this service must never be touched, mirroring
// provisionAssets. An existing resource whose controller-owned fields already
// match the desired ones is left untouched: updating it would bump the
// resourceVersion and, through the Owns() watch, re-enqueue this service into
// an unbounded reconcile loop.
func (r *InferenceServiceReconciler) applyResource(ctx context.Context, isvc *aiv1alpha1.InferenceService, obj client.Object) error {
	existing := obj.DeepCopyObject().(client.Object)
	err := r.Get(ctx, client.ObjectKey{Name: obj.GetName(), Namespace: obj.GetNamespace()}, existing)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, obj)
	}
	if err != nil {
		return err
	}
	if err := ensureOwned(existing, isvc.UID); err != nil {
		return err
	}
	if !resourceNeedsUpdate(existing, obj) {
		return nil
	}
	obj.SetResourceVersion(existing.GetResourceVersion())
	return r.Update(ctx, obj)
}

// resourceNeedsUpdate reports whether the controller-owned fields of an
// existing generated resource differ from the desired ones; each kind's
// comparator decides which fields those are.
func resourceNeedsUpdate(existing, desired client.Object) bool {
	switch desired.(type) {
	case *corev1.Service:
		return serviceNeedsUpdate(existing, desired)
	case *monitoringv1.ServiceMonitor:
		return serviceMonitorNeedsUpdate(existing, desired)
	}
	return true
}

// serviceMonitorNeedsUpdate reports whether the controller-owned fields of an
// existing ServiceMonitor differ from the desired ones: the labels, the scrape
// selector, the namespace selector and the endpoints. That is the whole surface
// the controller authors, so an external edit to any of it is reverted like any
// other drift; nothing outside it is compared.
//
// The comparison must stay exact in the other direction too. A field the
// controller writes that the API server defaulted on read would differ from the
// desired object every time, so every reconcile would rewrite the object and,
// through the Owns() watch, re-enqueue the InferenceService into a
// self-perpetuating loop. Nothing in the authored endpoint is defaulted — the
// "writes the endpoint exactly as authored" spec pins that assumption against a
// future CRD revision.
func serviceMonitorNeedsUpdate(existing, desired client.Object) bool {
	e, okE := existing.(*monitoringv1.ServiceMonitor)
	d, okD := desired.(*monitoringv1.ServiceMonitor)
	if !okE || !okD {
		return true
	}
	return !apiequality.Semantic.DeepEqual(e.Labels, d.Labels) ||
		!apiequality.Semantic.DeepEqual(e.Spec.Selector, d.Spec.Selector) ||
		!apiequality.Semantic.DeepEqual(e.Spec.NamespaceSelector, d.Spec.NamespaceSelector) ||
		!apiequality.Semantic.DeepEqual(e.Spec.Endpoints, d.Spec.Endpoints)
}

// serviceNeedsUpdate reports whether the controller-owned fields of an
// existing Service differ from the desired ones: the ObjectMeta labels and
// annotations, the selector, the ports and — when headless — the ClusterIP
// (headless is the literal "None"). Everything else on a Service is
// server-owned (the allocated ClusterIP, defaulted Protocol, ...) and must
// never be compared: treating server defaults as drift would update the
// Service on every reconcile and, through the Owns(Service) watch, re-enqueue
// the InferenceService into a self-perpetuating reconcile loop.
func serviceNeedsUpdate(existing, desired client.Object) bool {
	e, okE := existing.(*corev1.Service)
	d, okD := desired.(*corev1.Service)
	if !okE || !okD {
		return true
	}
	if !apiequality.Semantic.DeepEqual(e.Labels, d.Labels) ||
		!apiequality.Semantic.DeepEqual(e.Annotations, d.Annotations) ||
		!apiequality.Semantic.DeepEqual(e.Spec.Selector, d.Spec.Selector) {
		return true
	}
	if len(e.Spec.Ports) != len(d.Spec.Ports) {
		return true
	}
	for i := range d.Spec.Ports {
		if !servicePortEqual(e.Spec.Ports[i], d.Spec.Ports[i]) {
			return true
		}
	}
	// A cluster IP is server-allocated; only the headless marker is
	// controller-owned and must match.
	if d.Spec.ClusterIP == corev1.ClusterIPNone && e.Spec.ClusterIP != corev1.ClusterIPNone {
		return true
	}
	return false
}

// servicePortEqual compares the controller-authored fields of two service
// ports — name, port, protocol and targetPort — applying the API server's
// defaults (Protocol → TCP, TargetPort → Port) so a server-defaulted port
// does not look like drift. NodePort and other server-owned fields are not
// compared.
func servicePortEqual(e, d corev1.ServicePort) bool {
	if e.Name != d.Name || e.Port != d.Port {
		return false
	}
	if d.Protocol == "" {
		d.Protocol = corev1.ProtocolTCP
	}
	if e.Protocol != d.Protocol {
		return false
	}
	if d.TargetPort == (intstr.IntOrString{}) {
		d.TargetPort = intstr.FromInt32(d.Port)
	}
	return apiequality.Semantic.DeepEqual(e.TargetPort, d.TargetPort)
}

// applyWorkload creates one role's workload. It is only called when the
// workload does not exist yet: the caller gates creation on dependency
// readiness and makes the rollout/scale/skip decisions for existing workloads.
func (r *InferenceServiceReconciler) applyWorkload(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, role *aiv1alpha1.Role, rr *renderer.RenderedRole, rendered *renderer.Result, models map[string]*aiv1alpha1.ModelVersion, multiModel bool, runtimes map[string]renderer.RoleRuntime) error {
	return r.Create(ctx, r.desiredWorkload(isvc, profile, role, rr, rendered, models, multiModel, runtimes))
}

// desiredWorkload builds the role's Deployment or LeaderWorkerSet with the
// template-hash annotations (design §5.1). The pod spec's GPU resource name
// comes from the role's resolved runtime vendor; runtimes carries no GPU facts
// for a CPU-only role, whose resource is then the zero value. The role's model
// volume binds the claim of the role's own spec.modelRefs entry.
func (r *InferenceServiceReconciler) desiredWorkload(isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, role *aiv1alpha1.Role, rr *renderer.RenderedRole, rendered *renderer.Result, models map[string]*aiv1alpha1.ModelVersion, multiModel bool, runtimes map[string]renderer.RoleRuntime) client.Object {
	roleModel := models[role.Name]
	claimName := ""
	if roleModel != nil {
		claimName = modelClaimName(isvc.Name, roleModel.Name, multiModel)
	}
	podSpec := buildPodSpec(rr.PodTemplate, isvc.Name, roleModel, claimName, runtimes[role.Name].Resource, rr.ExtendedResources)
	// A role that opts into platform-managed RBAC runs as the account the
	// controller creates for it, whatever the profile left in the template.
	if serviceDiscoveryEnabled(role) {
		podSpec.ServiceAccountName = managedRBACName(isvc.Name, role.Name)
	}
	// Roles that referenced {{ model.credentialsPath }} get the S3 credentials
	// Secret volume injected (design §4.5).
	if rr.UsesCredentials {
		addCredentialsVolume(&podSpec, modelCredentialsSecretName(isvc.Name, roleModel.Name, multiModel))
	}
	// A multi-value node selection restricts each role to one of the chosen
	// nodes (design §3.2, resolved by the renderer) and is a required
	// nodeAffinity In term.
	for _, req := range rr.NodeAffinityRequirements {
		attachNodeAffinity(&podSpec, req.Label, req.Values)
	}
	// Every role gets the mount-type asset ConfigMaps injected (design §4.4);
	// added before hashing so the volumes are part of the pod hash.
	addMountAssetVolumes(&podSpec, isvc.Name, profile.Spec.Assets)
	// The service-wide podAntiAffinity (design §3.2) is a single profile-level
	// declaration propagated to every role, so no role is placed differently
	// from another. The strength — a hard spread, a soft one, or no term at all
	// — is the profile's rendered policy, which an override can drive.
	if aa := profile.Spec.PodAntiAffinity; aa != nil {
		attachServiceAntiAffinity(&podSpec, isvc.Name, aa.TopologyKey, aiv1alpha1.PodAntiAffinityPolicy(rendered.PodAntiAffinityPolicy))
	}
	mountsModel := len(rr.PodTemplate.Mounts) > 0
	// Hash the labels that are actually written to the pod template: a
	// podTemplate.labels change must roll out (design §5.1 hashes the rendered
	// pod template). The labels do not depend on the hash annotations, so they
	// are computed first.
	labels, _ := podObjectMeta(isvc.Name, role.Name, rr.PodTemplate, nil)
	hashAnnotations := templateHashAnnotations(podSpec, labels, rr.PodTemplate.Annotations, rendered.Overrides, rendered.Assets, rendered.AssetSources, roleModel, mountsModel)
	_, annotations := podObjectMeta(isvc.Name, role.Name, rr.PodTemplate, hashAnnotations)
	switch role.Workload.Kind {
	case aiv1alpha1.WorkloadKindLeaderWorkerSet:
		return desiredLWS(isvc, role, rr, podSpec, labels, annotations, r.Scheme)
	default:
		return desiredDeployment(isvc, role, rr, podSpec, labels, annotations, r.Scheme)
	}
}

// dependenciesReady reports whether every role this role depends on has its
// workload created and ready. Every DependsOn name is a declared role
// (topoOrder fails the apply on unknown dependencies), so it appears in the
// ordered loop whose rendered-lookup guard already validated the RenderedRole.
func (r *InferenceServiceReconciler) dependenciesReady(ctx context.Context, isvc *aiv1alpha1.InferenceService, rolesByName map[string]*aiv1alpha1.Role, renderedByName map[string]*renderer.RenderedRole, role *aiv1alpha1.Role, models map[string]*aiv1alpha1.ModelVersion, multiModel bool, gate *applyGate) (bool, error) {
	for _, dep := range role.DependsOn {
		if gate != nil {
			if replicas, ok := gate.replicas[dep]; ok && replicas == 0 {
				// A dependency the line-change gate holds at zero cannot become
				// ready while the gate is active; it must not block the dependant.
				continue
			}
		}
		depRole := rolesByName[dep]
		depRR := renderedByName[dep]
		ready, err := r.roleReady(ctx, isvc, depRole, depRR.Replicas, models[dep], multiModel)
		if err != nil {
			return false, err
		}
		if !ready {
			return false, nil
		}
	}
	return true, nil
}

// dependenciesConverged reports whether every role this role depends on has
// adopted the desired template — its template-hash matches the current render
// — and is ready (design §5.1 update order: a role's rollout starts only after
// its dependencies updated and converged). A dependency still on the old
// template, or mid-rollout (not enough ready replicas), blocks the dependant.
func (r *InferenceServiceReconciler) dependenciesConverged(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, rolesByName map[string]*aiv1alpha1.Role, renderedByName map[string]*renderer.RenderedRole, role *aiv1alpha1.Role, rendered *renderer.Result, models map[string]*aiv1alpha1.ModelVersion, multiModel bool, runtimes map[string]renderer.RoleRuntime, gate *applyGate) (bool, error) {
	for _, dep := range role.DependsOn {
		if gate != nil {
			if replicas, ok := gate.replicas[dep]; ok && replicas == 0 {
				// The gate holds this dependency at zero for a line-change step
				// (the endpoint during Upgrading); it has no target rollout to
				// wait for and cannot report ready.
				continue
			}
		}
		depRole := rolesByName[dep]
		depRR := renderedByName[dep]
		if depRole == nil || depRR == nil {
			// topoOrder fails the apply on unknown dependency names, so every
			// dependency resolves here.
			continue
		}
		existing, err := r.getWorkload(ctx, isvc, depRole)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		desired := r.desiredWorkload(isvc, profile, depRole, depRR, rendered, models, multiModel, runtimes)
		if existingHash(existing) != existingHash(desired) {
			// The dependency has not adopted the new template yet.
			return false, nil
		}
		adopted, err := r.workloadAdoptedWithPods(ctx, isvc, existing, depRole.Name, depRR.Replicas)
		if err != nil {
			return false, err
		}
		if !adopted {
			// Surplus, stale-generation or terminating Pods still keep the
			// dependency on a mixed line: wait for the old generation to exit.
			return false, nil
		}
		ready, err := r.roleReady(ctx, isvc, depRole, depRR.Replicas, models[dep], multiModel)
		if err != nil || !ready {
			return false, err
		}
	}
	return true, nil
}

// getWorkload gets the role's workload object — Deployment or LeaderWorkerSet
// per role.Workload.Kind — named <isvc>-<role>.
func (r *InferenceServiceReconciler) getWorkload(ctx context.Context, isvc *aiv1alpha1.InferenceService, role *aiv1alpha1.Role) (client.Object, error) {
	var obj client.Object
	switch role.Workload.Kind {
	case aiv1alpha1.WorkloadKindLeaderWorkerSet:
		obj = &leaderworkersetv1.LeaderWorkerSet{}
	default:
		obj = &appsv1.Deployment{}
	}
	err := r.Get(ctx, client.ObjectKey{Name: fmt.Sprintf("%s-%s", isvc.Name, role.Name), Namespace: isvc.Namespace}, obj)
	if err != nil {
		return nil, err
	}
	return obj, nil
}

// workloadPodTemplate returns the pod template of a Deployment or
// LeaderWorkerSet workload; ok=false for any other kind.
func workloadPodTemplate(obj client.Object) (*corev1.PodTemplateSpec, bool) {
	switch o := obj.(type) {
	case *appsv1.Deployment:
		return &o.Spec.Template, true
	case *leaderworkersetv1.LeaderWorkerSet:
		return &o.Spec.LeaderWorkerTemplate.WorkerTemplate, true
	}
	return nil, false
}

// existingHash is the template-hash annotation of the workload's pod template
// (design §5.1), "" when absent.
func existingHash(obj client.Object) string {
	pt, ok := workloadPodTemplate(obj)
	if !ok {
		return ""
	}
	return pt.Annotations[templateHashAnnotationKey]
}

// existingReplicas is the current *spec.replicas of the workload (nil → 0).
func existingReplicas(obj client.Object) int32 {
	switch o := obj.(type) {
	case *appsv1.Deployment:
		if o.Spec.Replicas != nil {
			return *o.Spec.Replicas
		}
	case *leaderworkersetv1.LeaderWorkerSet:
		if o.Spec.Replicas != nil {
			return *o.Spec.Replicas
		}
	}
	return 0
}

// desiredReplicas is the *spec.replicas of a desired workload object; it
// shares the accessor with existingReplicas.
func desiredReplicas(obj client.Object) int32 { return existingReplicas(obj) }

// existingGroupSize is the current *spec.leaderWorkerTemplate.size of a
// LeaderWorkerSet workload (0 for Deployments and when absent).
func existingGroupSize(obj client.Object) int32 {
	if o, ok := obj.(*leaderworkersetv1.LeaderWorkerSet); ok && o.Spec.LeaderWorkerTemplate.Size != nil {
		return *o.Spec.LeaderWorkerTemplate.Size
	}
	return 0
}

// desiredGroupSize is the *spec.leaderWorkerTemplate.size of a desired LWS
// workload; it shares the accessor with existingGroupSize.
func desiredGroupSize(obj client.Object) int32 { return existingGroupSize(obj) }

// intOrStringPtrEqual compares two optional IntOrString rollout fields.
func intOrStringPtrEqual(a, b *intstr.IntOrString) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// workloadRolloutEqual reports whether the existing workload's rolling update
// strategy already matches the desired one. A strategy-only edit must reach
// the existing workload: the strategy is not part of the pod template hash.
func workloadRolloutEqual(existing, desired client.Object) bool {
	switch e := existing.(type) {
	case *appsv1.Deployment:
		d, ok := desired.(*appsv1.Deployment)
		if !ok {
			return false
		}
		if e.Spec.Strategy.Type != d.Spec.Strategy.Type {
			return false
		}
		er, dr := e.Spec.Strategy.RollingUpdate, d.Spec.Strategy.RollingUpdate
		if (er == nil) != (dr == nil) {
			return false
		}
		if er == nil {
			return true
		}
		return intOrStringPtrEqual(er.MaxSurge, dr.MaxSurge) &&
			intOrStringPtrEqual(er.MaxUnavailable, dr.MaxUnavailable)
	case *leaderworkersetv1.LeaderWorkerSet:
		d, ok := desired.(*leaderworkersetv1.LeaderWorkerSet)
		if !ok {
			return false
		}
		if e.Spec.RolloutStrategy.Type != d.Spec.RolloutStrategy.Type {
			return false
		}
		er, dr := e.Spec.RolloutStrategy.RollingUpdateConfiguration, d.Spec.RolloutStrategy.RollingUpdateConfiguration
		if (er == nil) != (dr == nil) {
			return false
		}
		if er == nil {
			return true
		}
		return er.MaxSurge == dr.MaxSurge && er.MaxUnavailable == dr.MaxUnavailable
	}
	return true
}

// workloadReadyReplicas is the status.readyReplicas of a Deployment or
// LeaderWorkerSet workload (0 when the object does not exist).
func workloadReadyReplicas(obj client.Object) int32 {
	switch o := obj.(type) {
	case *appsv1.Deployment:
		return o.Status.ReadyReplicas
	case *leaderworkersetv1.LeaderWorkerSet:
		return o.Status.ReadyReplicas
	}
	return 0
}

// updateWorkload applies the desired workload — template change (rollout) —
// on top of the existing one: the desired object keeps the existing
// ResourceVersion.
func (r *InferenceServiceReconciler) updateWorkload(ctx context.Context, existing, desired client.Object) error {
	desired.SetResourceVersion(existing.GetResourceVersion())
	return r.Update(ctx, desired)
}

// scaleWorkload changes only the replicas of the existing workload.
func (r *InferenceServiceReconciler) scaleWorkload(ctx context.Context, existing client.Object, replicas int32) error {
	switch o := existing.(type) {
	case *appsv1.Deployment:
		o.Spec.Replicas = &replicas
	case *leaderworkersetv1.LeaderWorkerSet:
		o.Spec.Replicas = &replicas
	}
	return r.Update(ctx, existing)
}

// roleReady reports whether the role's workload exists with enough ready
// replicas, and — for roles mounting the model from PVC storage — that the
// model PVC is bound (ready gating on PVC, design §4.3).
func (r *InferenceServiceReconciler) roleReady(ctx context.Context, isvc *aiv1alpha1.InferenceService, role *aiv1alpha1.Role, desiredReplicas int64, roleModel *aiv1alpha1.ModelVersion, multiModel bool) (bool, error) {
	existing, err := r.getWorkload(ctx, isvc, role)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if int64(workloadReadyReplicas(existing)) < desiredReplicas {
		return false, nil
	}
	if len(role.PodTemplate.Mounts) > 0 && roleModel != nil && (roleModel.Spec.Storage.Strategy == aiv1alpha1.StorageStrategyDynamic || roleModel.Spec.Storage.Strategy == aiv1alpha1.StorageStrategyStatic) {
		pvc := &corev1.PersistentVolumeClaim{}
		err := r.Get(ctx, client.ObjectKey{Name: modelClaimName(isvc.Name, roleModel.Name, multiModel), Namespace: isvc.Namespace}, pvc)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if pvc.Status.Phase != corev1.ClaimBound {
			return false, nil
		}
	}
	return true, nil
}

// roleStatus builds the status of one role: the static topology plus the
// observed readiness. GPUType is the resolved product type of a GPU role and
// Image the rendered effective image (design §5.5 audit echoes). ReadyReplicas
// is read from the existing workload's status (0 when it does not exist).
// ServiceName is reported only when the role declares a service — a role
// without one has no Service to point at.
func roleStatus(role *aiv1alpha1.Role, rr *renderer.RenderedRole, isvc *aiv1alpha1.InferenceService, existing client.Object, ready bool, rt renderer.RoleRuntime, modelName string, credentials *aiv1alpha1.ModelCredentialsStatus) aiv1alpha1.RoleStatus {
	st := aiv1alpha1.RoleStatus{
		Name:          role.Name,
		Kind:          role.Workload.Kind,
		Replicas:      rr.Replicas,
		WorkloadName:  fmt.Sprintf("%s-%s", isvc.Name, role.Name),
		ReadyReplicas: int64(workloadReadyReplicas(existing)),
		Ready:         ready,
		GPUType:       rt.GPUType,
		Image:         rr.PodTemplate.Image,
		Model:         modelName,
		Credentials:   credentials,
	}
	if role.Service != nil {
		st.ServiceName = fmt.Sprintf("%s-%s", isvc.Name, role.Name)
	}
	if role.Workload.Kind == aiv1alpha1.WorkloadKindLeaderWorkerSet {
		st.GroupSize = ptr(rr.GroupSize)
	}
	return st
}

// cleanupOrphanWorkloads deletes the Deployments, LeaderWorkerSets and
// Services this service owns (ownerRef + managed-by label) whose name is no
// longer desired — or whose workload kind changed for a still-desired role
// name (a profile switch turning a role from Deployment to LeaderWorkerSet
// leaves the old-kind workload behind otherwise) — see deleteOrphanWorkload.
// Model PVCs are never touched.
func (r *InferenceServiceReconciler) cleanupOrphanWorkloads(ctx context.Context, isvc *aiv1alpha1.InferenceService, desiredPrefixes map[string]bool, desiredKinds map[string]aiv1alpha1.WorkloadKind) error {
	var deps appsv1.DeploymentList
	if err := r.List(ctx, &deps, client.InNamespace(isvc.Namespace),
		client.MatchingLabels{managedByLabelKey: managedByValue}); err != nil {
		return err
	}
	for i := range deps.Items {
		if err := r.deleteOrphanWorkload(ctx, isvc, desiredPrefixes, desiredKinds, &deps.Items[i]); err != nil {
			return err
		}
	}

	var lws leaderworkersetv1.LeaderWorkerSetList
	if err := r.List(ctx, &lws, client.InNamespace(isvc.Namespace),
		client.MatchingLabels{managedByLabelKey: managedByValue}); err != nil {
		return err
	}
	for i := range lws.Items {
		if err := r.deleteOrphanWorkload(ctx, isvc, desiredPrefixes, desiredKinds, &lws.Items[i]); err != nil {
			return err
		}
	}

	var svcs corev1.ServiceList
	if err := r.List(ctx, &svcs, client.InNamespace(isvc.Namespace),
		client.MatchingLabels{managedByLabelKey: managedByValue}); err != nil {
		return err
	}
	for i := range svcs.Items {
		if err := r.deleteOrphanWorkload(ctx, isvc, desiredPrefixes, desiredKinds, &svcs.Items[i]); err != nil {
			return err
		}
	}
	return nil
}

// deleteOrphanWorkload deletes one listed object when it is no longer desired:
// the name is not a desired prefix, or the name is desired but belongs to a
// workload of a different kind (the role's workload kind changed). The
// ownerRef must point at this service, like cleanupOrphanAssets.
func (r *InferenceServiceReconciler) deleteOrphanWorkload(ctx context.Context, isvc *aiv1alpha1.InferenceService, desiredPrefixes map[string]bool, desiredKinds map[string]aiv1alpha1.WorkloadKind, obj client.Object) error {
	name := obj.GetName()
	if desiredPrefixes[name] {
		// A desired name: keep a Service, and keep a workload whose kind
		// matches the role's. A workload of the old kind shares the name with
		// the Service and the new workload — it must go, the others stay.
		if kind, isWorkload := workloadKindOf(obj); !isWorkload || desiredKinds[name] == kind {
			return nil
		}
	}
	if owner := metav1.GetControllerOf(obj); owner == nil || owner.UID != isvc.UID {
		return nil
	}
	if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// workloadKindOf maps a workload object to its WorkloadKind; ok=false for
// anything else (Services share the <isvc>-<role> name with workloads and are
// never kind-checked).
func workloadKindOf(obj client.Object) (aiv1alpha1.WorkloadKind, bool) {
	switch obj.(type) {
	case *appsv1.Deployment:
		return aiv1alpha1.WorkloadKindDeployment, true
	case *leaderworkersetv1.LeaderWorkerSet:
		return aiv1alpha1.WorkloadKindLeaderWorkerSet, true
	}
	return "", false
}

// applyRoleWorkload performs the create/rollout/scale decision of one role
// (design §5.1) and reports what it did: whether anything was applied, whether
// the role is waiting on its dependencies, whether creation is gated on them
// (the caller then reports an unready status instead of reading the workload),
// the progressing reason, and the existing workload for the status echo.
func (r *InferenceServiceReconciler) applyRoleWorkload(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, role *aiv1alpha1.Role, rr *renderer.RenderedRole, rendered *renderer.Result, models map[string]*aiv1alpha1.ModelVersion, multiModel bool, runtimes map[string]renderer.RoleRuntime, rolesByName map[string]*aiv1alpha1.Role, renderedByName map[string]*renderer.RenderedRole, gate *applyGate) (client.Object, bool, bool, bool, ProgressingReason, error) {
	existing, err := r.getWorkload(ctx, isvc, role)
	switch {
	case apierrors.IsNotFound(err):
		if rr.Replicas != 0 {
			var ready bool
			var err error
			if gate != nil {
				// During a line-change phase a new dependent waits for its
				// dependency's target adoption, not merely an old-generation
				// ready count.
				ready, err = r.dependenciesConverged(ctx, isvc, profile, rolesByName, renderedByName, role, rendered, models, multiModel, runtimes, gate)
			} else {
				ready, err = r.dependenciesReady(ctx, isvc, rolesByName, renderedByName, role, models, multiModel, gate)
			}
			if err != nil {
				return nil, false, false, false, "", err
			}
			if !ready {
				return nil, false, true, true, ProgressingReconciling, nil
			}
		}
		if err := r.applyWorkload(ctx, isvc, profile, role, rr, rendered, models, multiModel, runtimes); err != nil {
			return nil, false, false, false, "", err
		}
		return nil, true, false, false, ProgressingReconciling, nil
	case err != nil:
		return nil, false, false, false, "", err
	}

	if err := ensureOwned(existing, isvc.UID); err != nil {
		return nil, false, false, false, "", err
	}
	desired := r.desiredWorkload(isvc, profile, role, rr, rendered, models, multiModel, runtimes)
	strategyDrifted := !workloadRolloutEqual(existing, desired)
	switch {
	case existingHash(existing) != existingHash(desired):
		// Template change: apply the new template (rollout) — but only after
		// every dependency has adopted the new template and is ready (design
		// §5.1: one role updates and converges before the next starts), so a
		// dependant never rolls out against a dependency that is mid-rollout.
		// The gate is re-evaluated on the next reconcile — the dependency's
		// readiness events drive it — so no progress state needs to persist.
		// Scaling to zero is the exception: nothing will run, and a drain must
		// not wait for backends it is about to replace.
		if desiredReplicas(desired) != 0 {
			converged, err := r.dependenciesConverged(ctx, isvc, profile, rolesByName, renderedByName, role, rendered, models, multiModel, runtimes, gate)
			if err != nil {
				return nil, false, false, false, "", err
			}
			if !converged {
				return existing, false, true, false, "", nil
			}
		}
		if err := r.updateWorkload(ctx, existing, desired); err != nil {
			return nil, false, false, false, "", err
		}
		return existing, true, false, false, ProgressingRollout, nil
	case existingReplicas(existing) != desiredReplicas(desired) || existingGroupSize(existing) != desiredGroupSize(desired):
		// Only the workload structure changed — replicas and/or the LWS group
		// size (design §3.2: size may be an override template). The template
		// is identical, so none of this is a rollout. A strategy change riding
		// along is written by the same whole-object update.
		if existingGroupSize(existing) != desiredGroupSize(desired) || strategyDrifted {
			// The group size or rollout strategy changed (alone or with
			// replicas): apply the whole desired object minus its Pod
			// template; the identical combined hash means a diagnostic
			// overrides annotation change must not restart pods.
			if err := r.updateWorkload(ctx, existing, workloadWithoutTemplateChange(existing, desired)); err != nil {
				return nil, false, false, false, "", err
			}
		} else {
			// Only replicas changed: scale without touching the template.
			if err := r.scaleWorkload(ctx, existing, desiredReplicas(desired)); err != nil {
				return nil, false, false, false, "", err
			}
		}
		return existing, true, false, false, ProgressingScaling, nil
	case strategyDrifted:
		// A rollout-strategy-only edit: update the strategy without
		// template-rollout gating or ProgressingRollout, since it does not
		// restart Pods. Rollout values stay out of the pod hash; keep the
		// existing Pod template so the diagnostic overrides annotation cannot
		// trigger a rollout.
		if err := r.updateWorkload(ctx, existing, workloadWithoutTemplateChange(existing, desired)); err != nil {
			return nil, false, false, false, "", err
		}
		return existing, true, false, false, "", nil
	}
	return existing, false, false, false, "", nil
}
