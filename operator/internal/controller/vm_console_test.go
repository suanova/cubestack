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
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	consoleTestNamespace = "team-a"
	consoleTestUID       = "uid-1"
	consoleProxySA       = "vm-console-proxy"
	testVerbGet          = "get"
)

func TestDesiredVMConsoleRoute(t *testing.T) {
	env := &aiv1alpha1.VMEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: consoleTestNamespace, UID: types.UID(consoleTestUID)},
	}
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "cubestack-gateway", Namespace: "envoy-gateway-system"},
	}
	cfg := VMEnvironmentControllerConfig{}.defaulted()

	route := desiredVMConsoleRoute(env, gw, cfg)
	if route.Name != "6-team-a-vm-vm-console" {
		t.Errorf("route name = %q, want 6-team-a-vm-vm-console", route.Name)
	}
	if route.Namespace != "cubestack-system" {
		t.Errorf("route namespace = %q, want cubestack-system", route.Namespace)
	}
	if route.Labels[vmEnvironmentLabelKey] != "vm" ||
		route.Labels[vmEnvironmentNamespaceLabelKey] != consoleTestNamespace {
		t.Errorf("route labels = %v, want environment identity", route.Labels)
	}
	if route.Annotations[vmEnvironmentUIDAnnotationKey] != consoleTestUID {
		t.Errorf("route annotations = %v, want UID uid-1", route.Annotations)
	}
	if len(route.Spec.ParentRefs) != 1 {
		t.Fatalf("parentRefs = %v, want one parent", route.Spec.ParentRefs)
	}
	parent := route.Spec.ParentRefs[0]
	if string(parent.Name) != "cubestack-gateway" || string(*parent.Namespace) != "envoy-gateway-system" {
		t.Errorf("parentRef = %+v, want the configured Gateway", parent)
	}
	if len(route.Spec.Rules) != 1 {
		t.Fatalf("rules = %d, want 1", len(route.Spec.Rules))
	}
	rule := route.Spec.Rules[0]
	if len(rule.Matches) != 1 || *rule.Matches[0].Path.Value != "/dev/team-a/vm/console" ||
		*rule.Matches[0].Path.Type != gatewayv1.PathMatchPathPrefix {
		t.Errorf("matches = %+v, want PathPrefix /dev/team-a/vm/console", rule.Matches)
	}
	if rule.Timeouts == nil || *rule.Timeouts.Request != gatewayv1.Duration("0s") ||
		*rule.Timeouts.BackendRequest != gatewayv1.Duration("0s") {
		t.Errorf("timeouts = %+v, want request and backendRequest 0s", rule.Timeouts)
	}
	if len(rule.BackendRefs) != 1 {
		t.Fatalf("backendRefs = %d, want 1", len(rule.BackendRefs))
	}
	backend := rule.BackendRefs[0].BackendRef
	if string(backend.Name) != "cubestack-vm-console-proxy" || *backend.Port != 80 {
		t.Errorf("backend = %+v, want cubestack-vm-console-proxy:80", backend)
	}
}

func TestVMConsoleRouteNameDisambiguatesNamespaceAndName(t *testing.T) {
	first := vmConsoleRouteName(&aiv1alpha1.VMEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "b-c", Namespace: "a"},
	})
	second := vmConsoleRouteName(&aiv1alpha1.VMEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "a-b"},
	})
	if first == second {
		t.Fatalf("distinct environments collapsed onto %q", first)
	}
}

func TestVMConsoleRouteNameIsUniqueForLongNames(t *testing.T) {
	makeEnv := func(name string) *aiv1alpha1.VMEnvironment {
		return &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "a-very-long-project-namespace"},
		}
	}
	first := vmConsoleRouteName(makeEnv(strings.Repeat("x", 60)))
	second := vmConsoleRouteName(makeEnv(strings.Repeat("x", 59) + "y"))
	if first == second {
		t.Fatalf("long names collapsed onto %q", first)
	}
	for _, name := range []string{first, second} {
		if len(name) > 63 {
			t.Errorf("derived route name %q exceeds 63 characters", name)
		}
	}
}

func TestMirrorConsoleSessionAt(t *testing.T) {
	later := metav1.NewTime(time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC))
	earlier := metav1.NewTime(time.Date(2026, 2, 1, 11, 0, 0, 0, time.UTC))
	mid := time.Date(2026, 2, 1, 11, 30, 0, 0, time.UTC)
	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)

	tests := []struct {
		name       string
		annotation string
		existing   *metav1.Time
		want       *time.Time
	}{
		{name: "no annotation keeps status", existing: nil, want: nil},
		{name: "valid stamp is mirrored in UTC", annotation: "2026-02-01T19:30:00+08:00", want: &mid},
		{name: "invalid stamp is ignored", annotation: "not-a-time", existing: &later, want: &later.Time},
		{name: "future stamp is ignored", annotation: future, existing: &earlier, want: &earlier.Time},
		{name: "older stamp is ignored", annotation: "2026-02-01T11:00:00Z", existing: &later, want: &later.Time},
		{name: "newer stamp advances status", annotation: "2026-02-01T11:30:00Z", existing: &earlier, want: &mid},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := &aiv1alpha1.VMEnvironment{}
			if tc.annotation != "" {
				env.Annotations = map[string]string{vmConsoleSessionAtAnnotationKey: tc.annotation}
			}
			desired := &aiv1alpha1.VMEnvironment{}
			desired.Status.LastActivityTime = tc.existing
			mirrorConsoleSessionAt(env, desired)
			switch {
			case tc.want == nil && desired.Status.LastActivityTime != nil:
				t.Errorf("LastActivityTime = %v, want nil", desired.Status.LastActivityTime)
			case tc.want == nil:
			case desired.Status.LastActivityTime == nil ||
				!desired.Status.LastActivityTime.Time.Equal(*tc.want):
				t.Errorf("LastActivityTime = %v, want %v", desired.Status.LastActivityTime, *tc.want)
			}
		})
	}
}

// TestConsoleProxyRBACMatchesDesign pins the proxy's ClusterRole to design
// §6.2.3: the whole permission list, so a verb added to the manifest without the
// design (or the reverse) fails here.
func TestConsoleProxyRBACMatchesDesign(t *testing.T) {
	role := readConsoleProxyClusterRole(t)
	want := []rbacv1.PolicyRule{
		{
			APIGroups: []string{"subresources.kubevirt.io"},
			Resources: []string{"virtualmachineinstances/vnc", "virtualmachineinstances/console"},
			Verbs:     []string{testVerbGet},
		},
		{
			APIGroups: []string{"ai.cubestack.io"},
			Resources: []string{"vmenvironments"},
			Verbs:     []string{testVerbGet, "list", "patch"},
		},
		{
			APIGroups: []string{"kubevirt.io"},
			Resources: []string{"virtualmachines", "virtualmachineinstances"},
			Verbs:     []string{testVerbGet, "list"},
		},
		{
			APIGroups: []string{"authorization.k8s.io"},
			Resources: []string{"subjectaccessreviews"},
			Verbs:     []string{"create"},
		},
	}
	if !reflect.DeepEqual(role.Rules, want) {
		t.Errorf("console proxy ClusterRole rules = %#v, want %#v (design §6.2.3)", role.Rules, want)
	}
}

// TestConsoleProxyNeverBoundInProjectNamespaces guards design §6.2.2 point 5:
// the proxy's ServiceAccount may only be a ClusterRoleBinding subject, never a
// project-namespace RoleBinding, because that would place its permissions in
// one project's namespace.
func TestConsoleProxyNeverBoundInProjectNamespaces(t *testing.T) {
	if !hasConsoleProxyClusterRoleBinding(t) {
		t.Fatal("config/consoleproxy has no ClusterRoleBinding for vm-console-proxy")
	}
	root := filepath.Join("..", "..", "config")
	roleBinding := regexp.MustCompile(`(?m)^kind:\s*RoleBinding\s*$`)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if roleBinding.Match(data) && strings.Contains(string(data), consoleProxySA) {
			t.Errorf("%s binds the vm-console-proxy ServiceAccount with a RoleBinding", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}

func readConsoleProxyClusterRole(t *testing.T) *rbacv1.ClusterRole {
	t.Helper()
	path := filepath.Join("..", "..", "config", "consoleproxy", "cluster_role.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var role rbacv1.ClusterRole
	if err := yaml.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096).Decode(&role); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	if role.Kind != "ClusterRole" || len(role.Rules) == 0 {
		t.Fatalf("%s decoded to %s with %d rules", path, role.Kind, len(role.Rules))
	}
	return &role
}

func hasConsoleProxyClusterRoleBinding(t *testing.T) bool {
	t.Helper()
	path := filepath.Join("..", "..", "config", "consoleproxy", "cluster_role_binding.yaml")
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	var binding rbacv1.ClusterRoleBinding
	if err := yaml.NewYAMLOrJSONDecoder(f, 4096).Decode(&binding); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	if binding.Kind != "ClusterRoleBinding" {
		t.Errorf("%s = %s, want ClusterRoleBinding", path, binding.Kind)
	}
	for _, subject := range binding.Subjects {
		if subject.Kind == rbacv1.ServiceAccountKind && subject.Name == consoleProxySA {
			return true
		}
	}
	return false
}

// createConsoleTestGateway creates the shared Gateway fixture with its address
// assigned and schedules its removal. A console route is only rendered while
// the Gateway exists, because its parentRef names the Gateway.
func createConsoleTestGateway() {
	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: vmTestGatewayName, Namespace: testNamespace},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "test-class",
			Listeners: []gatewayv1.Listener{{
				Name:     DefaultEndpointPortName,
				Port:     gatewayv1.PortNumber(80),
				Protocol: gatewayv1.HTTPProtocolType,
			}},
		},
	}
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, gateway))).To(Succeed())
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), gateway)).To(Succeed())
		gateway.Status.Addresses = []gatewayv1.GatewayStatusAddress{{
			Type: ptrTo(gatewayv1.IPAddressType), Value: testGatewayIP,
		}}
		g.Expect(k8sClient.Status().Update(ctx, gateway)).To(Succeed())
	}, 5*time.Second, 100*time.Millisecond).Should(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(ctx, gateway)
	})
}

var _ = Describe("VMEnvironment console route", func() {
	setProxyAvailable := func(available bool) {
		key := client.ObjectKey{Namespace: testNamespace, Name: defaultVMConsoleProxyName}
		proxy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, proxy)).To(Succeed())
		replicas := int32(1)
		if !available {
			// Kubernetes keeps Available=True on a Deployment scaled to zero.
			replicas = 0
		}
		proxy.Spec.Replicas = ptr(replicas)
		Expect(k8sClient.Update(ctx, proxy)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, proxy)).To(Succeed())
		proxy.Status.Replicas = replicas
		proxy.Status.ReadyReplicas = replicas
		proxy.Status.AvailableReplicas = replicas
		proxy.Status.Conditions = []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue,
		}}
		Expect(k8sClient.Status().Update(ctx, proxy)).To(Succeed())
	}

	It("reports ConsoleProxyUnavailable, keeps Running and SSH, then recovers", func() {
		createConsoleTestGateway()

		setProxyAvailable(false)
		DeferCleanup(func() {
			setProxyAvailable(true)
		})

		ensureLoopImage()
		name := vmLoopEnvName + "-console"
		env := createVMLoopEnvironment(name, true)
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)
		createVMLoopInstance(name)

		// Admit the SSH listener/route and the console route, keeping the proxy
		// unavailable: the console half keeps RouteReady False while SSH works.
		Eventually(func(g Gomega) {
			stampListenerSet(g, vmListenerSetName(env), true, "", "")
			routes := &gatewayv1.TCPRouteList{}
			g.Expect(k8sClient.List(ctx, routes, client.InNamespace(testNamespace),
				client.MatchingLabels{vmEnvironmentLabelKey: name})).To(Succeed())
			for i := range routes.Items {
				route := &routes.Items[i]
				wanted := gatewayRouteParents(route.Spec.ParentRefs[0], route.Generation, true, "", "")
				if !routesEqual(route.Status.Parents, wanted) {
					route.Status.Parents = wanted
					g.Expect(k8sClient.Status().Update(ctx, route)).To(Succeed())
				}
			}
			consoleRoutes := &gatewayv1.HTTPRouteList{}
			g.Expect(k8sClient.List(ctx, consoleRoutes, client.InNamespace(testNamespace),
				client.MatchingLabels{vmEnvironmentLabelKey: name})).To(Succeed())
			g.Expect(consoleRoutes.Items).NotTo(BeEmpty())
			for i := range consoleRoutes.Items {
				route := &consoleRoutes.Items[i]
				wanted := gatewayRouteParents(route.Spec.ParentRefs[0], route.Generation, true, "", "")
				if !routesEqual(route.Status.Parents, wanted) {
					route.Status.Parents = wanted
					g.Expect(k8sClient.Status().Update(ctx, route)).To(Succeed())
				}
			}

			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseRunning))
			condition := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionRouteReady)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(condition.Reason).To(Equal(reasonConsoleProxyUnavailable))
			// The console entries are withheld; the SSH endpoint stays published.
			g.Expect(got.Status.Endpoints).To(HaveLen(1))
			g.Expect(got.Status.Endpoints[0].Name).To(Equal(sshPortName))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(listVMEvents(name, reasonConsoleProxyUnavailable)).NotTo(BeEmpty())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		setProxyAvailable(true)
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionRouteReady)).To(BeTrue())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionReady)).To(BeTrue())
			names := make([]string, 0, len(got.Status.Endpoints))
			for _, endpoint := range got.Status.Endpoints {
				names = append(names, endpoint.Name)
			}
			g.Expect(names).To(Equal([]string{sshPortName, consoleVNCEndpointName, consoleSerialEndpointName}))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("deletes the console route when the environment goes", func() {
		createConsoleTestGateway()
		ensureLoopImage()
		name := vmLoopEnvName + "-console-delete"
		env := createVMLoopEnvironment(name, false)
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)

		route := &gatewayv1.HTTPRoute{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: vmConsoleRouteName(env),
			}, route)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Expect(k8sClient.Delete(ctx, env)).To(Succeed())
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(route), &gatewayv1.HTTPRoute{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("mirrors console-session-at into status.lastActivityTime", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-console-activity"
		env := createVMLoopEnvironment(name, false)
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)

		Eventually(func(g Gomega) {
			latest := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), latest)).To(Succeed())
			if latest.Annotations == nil {
				latest.Annotations = map[string]string{}
			}
			latest.Annotations[vmConsoleSessionAtAnnotationKey] = "2026-03-04T05:06:07Z"
			g.Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.LastActivityTime).NotTo(BeNil())
			g.Expect(got.Status.LastActivityTime.UTC().Format(time.RFC3339)).To(Equal("2026-03-04T05:06:07Z"))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})
})
