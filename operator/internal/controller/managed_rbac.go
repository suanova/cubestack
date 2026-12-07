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

// provisionRuntimeExtras provisions the S3 credentials copy and the managed
// discovery RBAC once assets and PVCs exist. Each failure is reported on the
// Provisioned condition before the error is returned, so the reconcile is
// requeued and the status write does not swallow it.
func (r *InferenceServiceReconciler) provisionRuntimeExtras(ctx context.Context, isvc, desired *aiv1alpha1.InferenceService, resolved *resolveResult, writeStatus func() error) (*aiv1alpha1.ModelCredentialsStatus, error) {
	credStatus, err := r.provisionModelCredentials(ctx, isvc, resolved.model)
	if err != nil {
		setProvisionedCondition(&desired.Status.Conditions, "SecretCopyFailed", err)
		if statusErr := writeStatus(); statusErr != nil {
			return nil, statusErr
		}
		return nil, err
	}
	// The RBAC a discovery router needs is part of provisioning: a Pod admitted
	// before its account and Role exist would fail discovery until the next
	// pass. A same-name foreign object is reported as a conflict instead of
	// being overwritten.
	if err := r.provisionManagedRBAC(ctx, isvc, desired, resolved.profile, writeStatus); err != nil {
		return nil, err
	}
	return credStatus, nil
}

// provisionManagedRBAC reconciles the platform-managed discovery RBAC of the
// service and reports a same-name foreign object as
// Provisioned=False/ManagedRBACConflict before returning the error that
// requeues the pass.
func (r *InferenceServiceReconciler) provisionManagedRBAC(ctx context.Context, isvc, desired *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, writeStatus func() error) error {
	if err := r.reconcileManagedRBAC(ctx, isvc, profile); err != nil {
		var conflict managedRBACConflictErr
		if errors.As(err, &conflict) {
			setProvisionedCondition(&desired.Status.Conditions, "ManagedRBACConflict", err)
			if statusErr := writeStatus(); statusErr != nil {
				return statusErr
			}
		}
		return err
	}
	return nil
}

// reconcileManagedRBAC creates, updates and deletes the platform-managed RBAC
// objects of every role that requests kubernetesAPI.serviceDiscovery, and
// deletes the ones whose role stopped requesting it (or disappeared). Only
// objects this service owns are ever deleted; a same-name foreign object is
// never touched — creating over it fails with managedRBACConflictErr instead.
func (r *InferenceServiceReconciler) reconcileManagedRBAC(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile) error {
	desired := desiredManagedRBAC(isvc, profile)
	desiredNames := make(map[string]bool, len(desired))
	for _, obj := range desired {
		desiredNames[obj.GetName()] = true
	}

	for _, listAndKind := range []struct {
		list client.ObjectList
		kind client.Object
	}{
		{&corev1.ServiceAccountList{}, &corev1.ServiceAccount{}},
		{&rbacv1.RoleList{}, &rbacv1.Role{}},
		{&rbacv1.RoleBindingList{}, &rbacv1.RoleBinding{}},
	} {
		if err := r.List(ctx, listAndKind.list, client.InNamespace(isvc.Namespace),
			client.MatchingLabels{inferenceServiceLabelKey: isvc.Name, managedByLabelKey: managedByValue}); err != nil {
			return err
		}
		items, err := listItems(listAndKind.list)
		if err != nil {
			return err
		}
		for _, item := range items {
			if desiredNames[item.GetName()] {
				continue
			}
			if owner := metav1.GetControllerOf(item); owner == nil || owner.UID != isvc.UID {
				continue
			}
			if err := r.Delete(ctx, item); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}

	for _, obj := range desired {
		if err := ctrl.SetControllerReference(isvc, obj, r.Scheme); err != nil {
			return err
		}
		existing := blankObjectOf(obj)
		err := r.Get(ctx, client.ObjectKeyFromObject(obj), existing)
		if apierrors.IsNotFound(err) {
			if err := r.Create(ctx, obj); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := ensureOwned(existing, isvc.UID); err != nil {
			return managedRBACConflictErr{err: err}
		}
		if !managedRBACDrifted(existing, obj) {
			continue
		}
		obj.SetResourceVersion(existing.GetResourceVersion())
		if err := r.Update(ctx, obj); err != nil {
			return err
		}
	}
	return nil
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
