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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete

// managedRBACCleanupRetryInterval is how often a pass retries a cleanup it
// deferred because old Pods still use the managed account.
const managedRBACCleanupRetryInterval = 30 * time.Second

// endpointslicesGroup is the API group of EndpointSlice, the resource a
// discovery router reads to find its workers.
const endpointslicesGroup = "discovery.k8s.io"

// managedRBACName is the ServiceAccount a role's Pods run as when the role
// requests platform-managed RBAC: <isvc>-<role>.
func managedRBACName(isvcName, roleName string) string { return isvcName + "-" + roleName }

// managedRoleName is the Role and RoleBinding that grant the managed
// ServiceAccount its EndpointSlice read access: <isvc>-<role>-endpointslices.
func managedRoleName(isvcName, roleName string) string {
	return isvcName + "-" + roleName + "-endpointslices"
}

// serviceDiscoveryEnabled reports whether the role opts into platform-managed
// EndpointSlice read access.
func serviceDiscoveryEnabled(role *aiv1alpha1.Role) bool {
	return role.PodTemplate.KubernetesAPI != nil && role.PodTemplate.KubernetesAPI.ServiceDiscovery
}

// managedRBACConflictErr marks a managed RBAC object whose name is already
// taken by an object this service does not own. The controller reports it as
// Provisioned=False/ManagedRBACConflict instead of overwriting the foreign
// object.
type managedRBACConflictErr struct{ err error }

func (e managedRBACConflictErr) Error() string { return e.err.Error() }
func (e managedRBACConflictErr) Unwrap() error { return e.err }

// desiredManagedRBAC renders the ServiceAccount, Role and RoleBinding of every
// role that enables kubernetesAPI.serviceDiscovery: the account the role's
// Pods run as, and the minimal grant — get/list/watch on endpointslices in the
// service namespace — a discovery router needs to find its workers.
func desiredManagedRBAC(isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile) []client.Object {
	var desired []client.Object
	for i := range profile.Spec.Roles {
		role := &profile.Spec.Roles[i]
		if !serviceDiscoveryEnabled(role) {
			continue
		}
		labels := managedLabels(isvc.Name, isvc.Spec.ProfileRef, role.Name)
		saName := managedRBACName(isvc.Name, role.Name)
		roleName := managedRoleName(isvc.Name, role.Name)
		meta := metav1.ObjectMeta{Name: saName, Namespace: isvc.Namespace, Labels: labels}
		desired = append(desired,
			&corev1.ServiceAccount{ObjectMeta: meta},
			&rbacv1.Role{
				ObjectMeta: metav1.ObjectMeta{Name: roleName, Namespace: isvc.Namespace, Labels: labels},
				Rules: []rbacv1.PolicyRule{{
					APIGroups: []string{endpointslicesGroup},
					Resources: []string{"endpointslices"},
					Verbs:     []string{"get", "list", "watch"},
				}},
			},
			&rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: roleName, Namespace: isvc.Namespace, Labels: labels},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "Role",
					Name:     roleName,
				},
				Subjects: []rbacv1.Subject{{
					Kind:      rbacv1.ServiceAccountKind,
					Name:      saName,
					Namespace: isvc.Namespace,
				}},
			})
	}
	return desired
}

// provisionManagedRBAC reconciles the platform-managed discovery RBAC of the
// service and reports a same-name foreign object as
// Provisioned=False/ManagedRBACConflict before returning the error that
// requeues the pass. Other provisioning errors are reported as
// Provisioned=False/ManagedRBACFailed; the original error is always returned so
// the pass retries, even when the status write fails. pending reports a
// cleanup deferred because old Pods still use the managed account.
func (r *InferenceServiceReconciler) provisionManagedRBAC(ctx context.Context, isvc, desired *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, writeStatus func() error) (pending bool, err error) {
	pending, err = r.reconcileManagedRBAC(ctx, isvc, profile)
	if err != nil {
		reason := "ManagedRBACFailed"
		var conflict managedRBACConflictErr
		if errors.As(err, &conflict) {
			reason = "ManagedRBACConflict"
		}
		setProvisionedCondition(&desired.Status.Conditions, reason, err)
		if statusErr := writeStatus(); statusErr != nil {
			// Preserve the provisioning error: it is what drives the retry.
			ctrl.LoggerFrom(ctx).Error(statusErr, "failed to write InferenceService status")
		}
		return false, err
	}
	return pending, nil
}

// managedRBACKey identifies a managed object by kind and name: one role's
// ServiceAccount can share a name with another role's Role (role
// "router-endpointslices"), so a desired name alone must not keep an obsolete
// object of a different kind alive.
func managedRBACKey(obj client.Object) string {
	return fmt.Sprintf("%T/%s", obj, obj.GetName())
}

// activeServiceAccounts returns the ServiceAccount names still referenced by
// Pods in the namespace. A terminating Pod still counts: its API requests can
// continue until the Pod is gone.
func (r *InferenceServiceReconciler) activeServiceAccounts(ctx context.Context, namespace string) (map[string]bool, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	used := make(map[string]bool)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		if pod.Spec.ServiceAccountName != "" {
			used[pod.Spec.ServiceAccountName] = true
		}
	}
	return used, nil
}

// managedRBACInUse reports whether an obsolete managed grant must be kept
// because a Pod still runs as its ServiceAccount. RoleBindings name their
// subject directly; a Role is tied to the account by the controller's
// <account>-endpointslices naming convention.
func managedRBACInUse(obj client.Object, usedAccounts map[string]bool) bool {
	switch o := obj.(type) {
	case *corev1.ServiceAccount:
		return usedAccounts[o.Name]
	case *rbacv1.RoleBinding:
		for _, subject := range o.Subjects {
			if subject.Kind == rbacv1.ServiceAccountKind && usedAccounts[subject.Name] {
				return true
			}
		}
		return false
	case *rbacv1.Role:
		saName := strings.TrimSuffix(o.Name, "-endpointslices")
		return saName != o.Name && usedAccounts[saName]
	}
	return false
}

// referencedServiceAccounts returns the ServiceAccount names the desired
// profile explicitly selects through podTemplate.serviceAccountName. Such an
// account must survive cleanup even when no Pod uses it yet: the profile
// resolution just accepted its existence, and deleting it would make the
// service unresolved.
func referencedServiceAccounts(profile *aiv1alpha1.InferenceRuntimeProfile) map[string]bool {
	refs := make(map[string]bool)
	for i := range profile.Spec.Roles {
		if sa := profile.Spec.Roles[i].PodTemplate.ServiceAccountName; sa != "" {
			refs[sa] = true
		}
	}
	return refs
}

// reconcileManagedRBAC creates, updates and deletes the platform-managed RBAC
// objects of every role that requests kubernetesAPI.serviceDiscovery, and
// deletes the ones whose role stopped requesting it (or disappeared). Only
// objects this service owns are ever deleted; a same-name foreign object is
// never touched — creating over it fails with managedRBACConflictErr instead.
// Cleanup discovers the owned objects by their controller owner reference, not
// by mutable labels, and keeps an obsolete object while any live Pod still
// runs as its ServiceAccount; pending reports such a deferred cleanup.
func (r *InferenceServiceReconciler) reconcileManagedRBAC(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile) (pending bool, err error) {
	desired := desiredManagedRBAC(isvc, profile)
	desiredKeys := make(map[string]bool, len(desired))
	for _, obj := range desired {
		desiredKeys[managedRBACKey(obj)] = true
	}

	var obsolete []client.Object
	for _, listAndKind := range []struct {
		list client.ObjectList
		kind client.Object
	}{
		{&corev1.ServiceAccountList{}, &corev1.ServiceAccount{}},
		{&rbacv1.RoleList{}, &rbacv1.Role{}},
		{&rbacv1.RoleBindingList{}, &rbacv1.RoleBinding{}},
	} {
		if err := r.List(ctx, listAndKind.list, client.InNamespace(isvc.Namespace)); err != nil {
			return false, err
		}
		items, err := listItems(listAndKind.list)
		if err != nil {
			return false, err
		}
		for _, item := range items {
			if desiredKeys[managedRBACKey(item)] {
				continue
			}
			if owner := metav1.GetControllerOf(item); owner == nil || owner.UID != isvc.UID {
				continue
			}
			obsolete = append(obsolete, item)
		}
	}
	if len(obsolete) > 0 {
		used, err := r.activeServiceAccounts(ctx, isvc.Namespace)
		if err != nil {
			return false, err
		}
		referenced := referencedServiceAccounts(profile)
		for _, item := range obsolete {
			if sa, ok := item.(*corev1.ServiceAccount); ok && referenced[sa.Name] {
				// The desired profile explicitly selected this account; keep it
				// without scheduling a retry (the grant is still obsolete).
				continue
			}
			if managedRBACInUse(item, used) {
				pending = true
				continue
			}
			if err := r.Delete(ctx, item); err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
		}
	}

	for _, obj := range desired {
		if err := ctrl.SetControllerReference(isvc, obj, r.Scheme); err != nil {
			return false, err
		}
		existing := blankObjectOf(obj)
		err := r.Get(ctx, client.ObjectKeyFromObject(obj), existing)
		if apierrors.IsNotFound(err) {
			if err := r.Create(ctx, obj); err != nil {
				return false, err
			}
			continue
		}
		if err != nil {
			return false, err
		}
		if err := ensureOwned(existing, isvc.UID); err != nil {
			return false, managedRBACConflictErr{err: err}
		}
		if !managedRBACDrifted(existing, obj) {
			continue
		}
		obj.SetResourceVersion(existing.GetResourceVersion())
		if err := r.Update(ctx, obj); err != nil {
			return false, err
		}
	}
	return pending, nil
}

// listItems returns the items of a typed list as client.Objects.
func listItems(list client.ObjectList) ([]client.Object, error) {
	switch l := list.(type) {
	case *corev1.ServiceAccountList:
		items := make([]client.Object, 0, len(l.Items))
		for i := range l.Items {
			items = append(items, &l.Items[i])
		}
		return items, nil
	case *rbacv1.RoleList:
		items := make([]client.Object, 0, len(l.Items))
		for i := range l.Items {
			items = append(items, &l.Items[i])
		}
		return items, nil
	case *rbacv1.RoleBindingList:
		items := make([]client.Object, 0, len(l.Items))
		for i := range l.Items {
			items = append(items, &l.Items[i])
		}
		return items, nil
	}
	return nil, fmt.Errorf("unknown managed RBAC list type %T", list)
}

// blankObjectOf returns an empty object of the same kind as obj.
func blankObjectOf(obj client.Object) client.Object {
	switch obj.(type) {
	case *corev1.ServiceAccount:
		return &corev1.ServiceAccount{}
	case *rbacv1.Role:
		return &rbacv1.Role{}
	default:
		return &rbacv1.RoleBinding{}
	}
}

// managedRBACDrifted reports whether an existing authorization object says
// something different from the desired one, over the fields this controller
// owns. A ServiceAccount carries none of them — the server fills in its secrets
// and a user may add labels — so only the Role's rules and the RoleBinding's
// roleRef/subjects are compared.
func managedRBACDrifted(existing, desired client.Object) bool {
	switch want := desired.(type) {
	case *rbacv1.Role:
		return !equality.Semantic.DeepEqual(existing.(*rbacv1.Role).Rules, want.Rules)
	case *rbacv1.RoleBinding:
		got := existing.(*rbacv1.RoleBinding)
		return !equality.Semantic.DeepEqual(got.RoleRef, want.RoleRef) ||
			!equality.Semantic.DeepEqual(got.Subjects, want.Subjects)
	default:
		return false
	}
}
