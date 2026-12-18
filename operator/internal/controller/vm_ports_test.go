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
	"testing"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	vmTestGatewayNamespace = "gateway-system"
	vmTestPortWeb          = "web"
	vmTestPortPostgres     = "postgres"
	vmTestPortDNS          = "dns"
	vmTestHTTPHost         = "1.2.3.4:80"
	vmTestRivalEnvName     = "rival"
	vmTestRivalUID         = "rival-uid"
)

func vmPortsTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := aiv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add ai scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatalf("add gateway scheme: %v", err)
	}
	return scheme
}

func vmPortsTestConfig() VMEnvironmentControllerConfig {
	return VMEnvironmentControllerConfig{
		GatewayName:      testGatewayName,
		GatewayNamespace: vmTestGatewayNamespace,
		L4PortRangeStart: 20000,
		L4PortRangeEnd:   20010,
	}.defaulted()
}

func disabledVMSSH() *aiv1alpha1.VMSSHSpec {
	disabled := false
	return &aiv1alpha1.VMSSHSpec{Enabled: &disabled}
}

func TestVMPortFindings(t *testing.T) {
	base := func(ports ...aiv1alpha1.PortSpec) *aiv1alpha1.VMEnvironment {
		env := vmTestEnvironment()
		env.Spec.Ports = ports
		return env
	}

	tests := []struct {
		name        string
		ports       []aiv1alpha1.PortSpec
		wantReasons []string
		wantMessage string
	}{
		{
			name: "valid http tcp and udp ports",
			ports: []aiv1alpha1.PortSpec{
				{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
				{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
				{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
			},
		},
		{
			name:        "reserved ssh name",
			ports:       []aiv1alpha1.PortSpec{{Name: sshPortName, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 2222}},
			wantReasons: []string{reasonPortCollision},
			wantMessage: vmReservedPortMessage,
		},
		{
			name:        "reserved vnc name",
			ports:       []aiv1alpha1.PortSpec{{Name: consoleVNCEndpointName, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 6080}},
			wantReasons: []string{reasonPortCollision},
			wantMessage: vmReservedPortMessage,
		},
		{
			name:        "reserved serial name",
			ports:       []aiv1alpha1.PortSpec{{Name: consoleSerialEndpointName, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 4444}},
			wantReasons: []string{reasonPortCollision},
			wantMessage: vmReservedPortMessage,
		},
		{
			name: "duplicate name",
			ports: []aiv1alpha1.PortSpec{
				{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
				{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8081},
			},
			wantReasons: []string{reasonPortCollision},
			wantMessage: "declared more than once",
		},
		{
			name: "tcp before udp on one guest port",
			ports: []aiv1alpha1.PortSpec{
				{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
				{Name: "postgres-udp", Type: aiv1alpha1.PortTypeUDP, ContainerPort: 5432},
			},
			wantReasons: []string{reasonPortCollision},
			wantMessage: "guest port 5432",
		},
		{
			name: "udp before tcp on one guest port",
			ports: []aiv1alpha1.PortSpec{
				{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
				{Name: "dns-tcp", Type: aiv1alpha1.PortTypeTCP, ContainerPort: 53},
			},
			wantReasons: []string{reasonPortCollision},
			wantMessage: "guest port 53",
		},
		{
			name:        "protocol outside the data plane",
			ports:       []aiv1alpha1.PortSpec{{Name: "sctp", Type: aiv1alpha1.PortType("sctp"), ContainerPort: 9000}},
			wantReasons: []string{reasonNotSupported},
			wantMessage: "not supported by the data plane",
		},
		{
			name:        "name invalid for a Service port",
			ports:       []aiv1alpha1.PortSpec{{Name: "web_metrics", Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}},
			wantReasons: []string{reasonPortNameInvalid},
			wantMessage: "not a valid Service port name",
		},
		{
			name:  "long DNS-1123 label is a valid Service port name",
			ports: []aiv1alpha1.PortSpec{{Name: "http-metrics-exporter", Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}},
		},
		{
			name:        "http on the guest SSH port",
			ports:       []aiv1alpha1.PortSpec{{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: vmSSHPort}},
			wantReasons: []string{reasonPortCollision},
			wantMessage: "guest port 22",
		},
		{
			name:        "tcp on the guest SSH port",
			ports:       []aiv1alpha1.PortSpec{{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: vmSSHPort}},
			wantReasons: []string{reasonPortCollision},
			wantMessage: "guest port 22",
		},
		{
			name:        "udp on the guest SSH port number is separate",
			ports:       []aiv1alpha1.PortSpec{{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: vmSSHPort}},
			wantReasons: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			findings := vmPortFindings(base(tc.ports...))
			if len(findings) != len(tc.wantReasons) {
				t.Fatalf("findings = %+v, want %d", findings, len(tc.wantReasons))
			}
			for i, want := range tc.wantReasons {
				if findings[i].reason != want {
					t.Errorf("finding[%d].reason = %q, want %q", i, findings[i].reason, want)
				}
				if tc.wantMessage != "" && !strings.Contains(findings[i].message, tc.wantMessage) {
					t.Errorf("finding[%d].message = %q, want substring %q", i, findings[i].message, tc.wantMessage)
				}
			}
		})
	}
}

func TestVMPortFindingsRejectsRouteLimits(t *testing.T) {
	base := func(ports ...aiv1alpha1.PortSpec) *aiv1alpha1.VMEnvironment {
		env := vmTestEnvironment()
		env.Spec.Ports = ports
		return env
	}
	httpPorts := func(n int) []aiv1alpha1.PortSpec {
		ports := make([]aiv1alpha1.PortSpec, 0, n)
		for i := range n {
			ports = append(ports, aiv1alpha1.PortSpec{
				Name: fmt.Sprintf("web%d", i), Type: aiv1alpha1.PortTypeHTTP, ContainerPort: int32(8000 + i),
			})
		}
		return ports
	}
	tcpPorts := func(n int) []aiv1alpha1.PortSpec {
		ports := make([]aiv1alpha1.PortSpec, 0, n)
		for i := range n {
			ports = append(ports, aiv1alpha1.PortSpec{
				Name: fmt.Sprintf("tcp%d", i), Type: aiv1alpha1.PortTypeTCP, ContainerPort: int32(9000 + i),
			})
		}
		return ports
	}

	if findings := vmPortFindings(base(httpPorts(vmHTTPRouteMaxRules)...)); len(findings) != 0 {
		t.Errorf("findings at %d http ports = %+v, want none", vmHTTPRouteMaxRules, findings)
	}
	findings := vmPortFindings(base(httpPorts(vmHTTPRouteMaxRules + 1)...))
	if len(findings) != 1 || findings[0].reason != reasonNotSupported ||
		!strings.Contains(findings[0].message, "at most 16 rules") {
		t.Errorf("findings at %d http ports = %+v, want one NotSupported naming the 16-rule limit",
			vmHTTPRouteMaxRules+1, findings)
	}

	// SSH counts toward the ListenerSet limit: 63 application TCP ports plus
	// SSH fill 64 listeners, one more application port overflows it.
	if findings := vmPortFindings(base(tcpPorts(vmListenerSetMaxListeners - 1)...)); len(findings) != 0 {
		t.Errorf("findings with SSH and %d tcp ports = %+v, want none", vmListenerSetMaxListeners-1, findings)
	}
	findings = vmPortFindings(base(tcpPorts(vmListenerSetMaxListeners)...))
	if len(findings) != 1 || findings[0].reason != reasonNotSupported ||
		!strings.Contains(findings[0].message, "at most 64 listeners") {
		t.Errorf("findings with SSH and %d tcp ports = %+v, want one NotSupported naming the 64-listener limit",
			vmListenerSetMaxListeners, findings)
	}
}

func TestVMServiceMapsContainerPortToGuestPort(t *testing.T) {
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
	}
	svc := newVMSSHService(env)
	want := []corev1.ServicePort{
		{Name: sshPortName, Protocol: corev1.ProtocolTCP, Port: 22, TargetPort: intstr.FromInt32(22)},
		{Name: vmTestPortWeb, Protocol: corev1.ProtocolTCP, Port: 8080, TargetPort: intstr.FromInt32(8080)},
		{Name: vmTestPortPostgres, Protocol: corev1.ProtocolTCP, Port: 5432, TargetPort: intstr.FromInt32(5432)},
		{Name: vmTestPortDNS, Protocol: corev1.ProtocolUDP, Port: 53, TargetPort: intstr.FromInt32(53)},
	}
	if len(svc.Spec.Ports) != len(want) {
		t.Fatalf("service ports = %+v, want %+v", svc.Spec.Ports, want)
	}
	for i := range want {
		got := svc.Spec.Ports[i]
		if got.Name != want[i].Name || got.Protocol != want[i].Protocol ||
			got.Port != want[i].Port || got.TargetPort != want[i].TargetPort {
			t.Errorf("service port[%d] = %+v, want %+v", i, got, want[i])
		}
	}
}

func TestVMServiceDeduplicatesSharedGuestPort(t *testing.T) {
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 22},
	}
	svc := newVMSSHService(env)
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Name != sshPortName {
		t.Fatalf("service ports = %+v, want the single shared TCP port", svc.Spec.Ports)
	}
}

func TestVML4PortNames(t *testing.T) {
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
	}
	if got := vmL4PortNames(env); len(got) != 3 || got[0] != sshPortName || got[1] != vmTestPortPostgres || got[2] != vmTestPortDNS {
		t.Errorf("vmL4PortNames with ssh = %v, want [ssh postgres dns]", got)
	}
	env.Spec.SSH = disabledVMSSH()
	if got := vmL4PortNames(env); len(got) != 2 || got[0] != vmTestPortPostgres || got[1] != vmTestPortDNS {
		t.Errorf("vmL4PortNames without ssh = %v, want [postgres dns]", got)
	}
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}}
	if vmL4Exposed(env) {
		t.Error("http-only environment with ssh disabled should not draw an L4 listener")
	}
	if !vmServiceNeeded(env) {
		t.Error("http-only environment still needs its guest Service")
	}
}

func TestDesiredVMAppHTTPRoute(t *testing.T) {
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
		{Name: "metrics", ContainerPort: 9090},
	}
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: testGatewayName, Namespace: vmTestGatewayNamespace}}
	route := desiredVMAppHTTPRoute(env, gw)

	if route.Name != vmHTTPRouteName(env) || route.Namespace != env.Namespace {
		t.Errorf("route = %s/%s, want %s/%s", route.Namespace, route.Name, env.Namespace, vmHTTPRouteName(env))
	}
	if route.Labels[vmEnvironmentLabelKey] != env.Name {
		t.Errorf("labels = %v, want environment label", route.Labels)
	}
	if len(route.Spec.ParentRefs) != 1 || string(route.Spec.ParentRefs[0].Name) != testGatewayName {
		t.Errorf("parentRefs = %+v, want the configured gateway", route.Spec.ParentRefs)
	}
	if len(route.Spec.Rules) != 2 {
		t.Fatalf("rules = %d, want 2 HTTP ports", len(route.Spec.Rules))
	}
	wantPaths := []string{
		"/dev/" + env.Namespace + "/" + env.Name + "/port/web/",
		"/dev/" + env.Namespace + "/" + env.Name + "/port/metrics/",
	}
	wantPorts := []int32{8080, 9090}
	for i, rule := range route.Spec.Rules {
		match := rule.Matches[0]
		if *match.Path.Type != gatewayv1.PathMatchPathPrefix || *match.Path.Value != wantPaths[i] {
			t.Errorf("rule[%d] match = %+v, want PathPrefix %s", i, match.Path, wantPaths[i])
		}
		backend := rule.BackendRefs[0].BackendRef
		if string(backend.Name) != vmSSHServiceName(env) || *backend.Port != wantPorts[i] {
			t.Errorf("rule[%d] backend = %+v, want %s:%d", i, backend, vmSSHServiceName(env), wantPorts[i])
		}
	}
}

func TestDesiredVML4RoutesAndListenerSet(t *testing.T) {
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
	}
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: testGatewayName, Namespace: vmTestGatewayNamespace}}
	ports := map[string]int32{sshPortName: 30000, vmTestPortDNS: 30001, vmTestPortPostgres: 30002}

	set := desiredVMListenerSet(env, gw, ports)
	if set.Name != vmListenerSetName(env) || set.Namespace != env.Namespace {
		t.Errorf("ListenerSet = %s/%s, want %s/%s", set.Namespace, set.Name, env.Namespace, vmListenerSetName(env))
	}
	if len(set.Spec.Listeners) != 3 {
		t.Fatalf("listeners = %d, want 3", len(set.Spec.Listeners))
	}
	wantListeners := []struct {
		name     string
		protocol gatewayv1.ProtocolType
		kind     string
		port     int32
	}{
		{"ssh-tcp-30000", gatewayv1.TCPProtocolType, tcpRouteKind, 30000},
		{"dns-udp-30001", gatewayv1.UDPProtocolType, udpRouteKind, 30001},
		{"postgres-tcp-30002", gatewayv1.TCPProtocolType, tcpRouteKind, 30002},
	}
	for i, want := range wantListeners {
		got := set.Spec.Listeners[i]
		if string(got.Name) != want.name || got.Protocol != want.protocol || got.Port != want.port {
			t.Errorf("listener[%d] = %+v, want %+v", i, got, want)
		}
		kind := got.AllowedRoutes.Kinds[0]
		if string(*kind.Group) != gatewayAPIGroup || string(kind.Kind) != want.kind {
			t.Errorf("listener[%d] allowed kind = %+v, want %s", i, kind, want.kind)
		}
	}

	tcpRoute := desiredVMTCPRoute(env, vmTestPortPostgres, 30002)
	if tcpRoute.Name != vmTCPRouteName(env, 30002) {
		t.Errorf("TCPRoute name = %q, want %q", tcpRoute.Name, vmTCPRouteName(env, 30002))
	}
	section := tcpRoute.Spec.ParentRefs[0].SectionName
	if *section != "postgres-tcp-30002" {
		t.Errorf("TCPRoute section = %q, want postgres-tcp-30002", *section)
	}
	backend := tcpRoute.Spec.Rules[0].BackendRefs[0]
	if string(backend.Name) != vmSSHServiceName(env) || *backend.Port != 5432 {
		t.Errorf("TCPRoute backend = %+v, want guest port 5432", backend)
	}

	udpRoute := desiredVMUDPRoute(env, vmTestPortDNS, 30001)
	if udpRoute.Name != vmUDPRouteName(env, 30001) {
		t.Errorf("UDPRoute name = %q, want %q", udpRoute.Name, vmUDPRouteName(env, 30001))
	}
	udpSection := udpRoute.Spec.ParentRefs[0].SectionName
	if *udpSection != "dns-udp-30001" {
		t.Errorf("UDPRoute section = %q, want dns-udp-30001", *udpSection)
	}
	udpBackend := udpRoute.Spec.Rules[0].BackendRefs[0]
	if string(udpBackend.Name) != vmSSHServiceName(env) || *udpBackend.Port != 53 {
		t.Errorf("UDPRoute backend = %+v, want guest port 53", udpBackend)
	}
}

func TestVMEndpointsAssemblyAndWithdrawal(t *testing.T) {
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
	}
	route := vmRouteState{
		ready:        true,
		address:      "ssh://user@1.2.3.4:31000",
		listenerPort: 30000,
		gatewayIP:    testGatewayIP,
		ports:        map[string]int32{sshPortName: 30000, vmTestPortPostgres: 30001, vmTestPortDNS: 30002},
		external:     map[int32]int32{30000: 31000, 30001: 31001, 30002: 31002},
		httpHost:     vmTestHTTPHost,
		httpPort:     80,
		consoleHost:  vmTestHTTPHost,
	}

	got := vmEndpoints(env, aiv1alpha1.VMPhaseRunning, route)
	want := []aiv1alpha1.Endpoint{
		{Name: sshPortName, Address: "ssh://user@1.2.3.4:31000", ListenerPort: 30000},
		{Name: consoleVNCEndpointName, Address: "vnc://1.2.3.4:80/dev/default/vm-env-test/console/vnc"},
		{Name: consoleSerialEndpointName, Address: "serial://1.2.3.4:80/dev/default/vm-env-test/console/serial"},
		{Name: vmTestPortWeb, Address: "http://1.2.3.4:80/dev/default/vm-env-test/port/web/", ListenerPort: 80},
		{Name: vmTestPortPostgres, Address: "1.2.3.4:31001", ListenerPort: 30001},
		{Name: vmTestPortDNS, Address: "1.2.3.4:31002", ListenerPort: 30002},
	}
	if len(got) != len(want) {
		t.Fatalf("endpoints = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("endpoint[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	for _, phase := range []aiv1alpha1.VMPhaseName{
		aiv1alpha1.VMPhaseStopped, aiv1alpha1.VMPhasePending, aiv1alpha1.VMPhaseFailed,
	} {
		if stopped := vmEndpoints(env, phase, route); stopped != nil {
			t.Errorf("endpoints at phase %s = %+v, want nil", phase, stopped)
		}
	}

	// Starting again with the held listener port restores the same addresses.
	restarted := vmEndpoints(env, aiv1alpha1.VMPhaseRunning, route)
	if restarted[4].ListenerPort != want[4].ListenerPort || restarted[5].ListenerPort != want[5].ListenerPort {
		t.Errorf("restarted listener ports = %+v, want %d and %d",
			restarted, want[4].ListenerPort, want[5].ListenerPort)
	}
}

func TestVMEndpointsWithholdSurfacesSeparately(t *testing.T) {
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
	}
	// L4 is published while the application HTTP route is not ready yet.
	route := vmRouteState{
		address: "ssh://user@1.2.3.4:20000", listenerPort: 20000,
		gatewayIP: testGatewayIP,
		ports:     map[string]int32{vmTestPortDNS: 20001},
		external:  map[int32]int32{20000: 20000, 20001: 20001},
	}
	got := vmEndpoints(env, aiv1alpha1.VMPhaseRunning, route)
	names := make([]string, 0, len(got))
	for _, ep := range got {
		names = append(names, ep.Name)
	}
	if strings.Join(names, ",") != "ssh,dns" {
		t.Errorf("endpoint names = %v, want [ssh dns]", names)
	}
	if got[1].Address != "1.2.3.4:20001" {
		t.Errorf("dns address = %q, want 1.2.3.4:20001", got[1].Address)
	}

	// Only the application HTTP route is ready: only the HTTP endpoint appears.
	onlyHTTP := vmEndpoints(env, aiv1alpha1.VMPhaseRunning, vmRouteState{
		httpHost: vmTestHTTPHost, httpPort: 80,
	})
	if len(onlyHTTP) != 1 || onlyHTTP[0].Name != vmTestPortWeb {
		t.Errorf("HTTP-only endpoints = %+v, want the web endpoint", onlyHTTP)
	}

	// A port whose external mapping is unknown publishes no endpoint.
	unmapped := vmEndpoints(env, aiv1alpha1.VMPhaseRunning, vmRouteState{
		gatewayIP: testGatewayIP,
		ports:     map[string]int32{vmTestPortDNS: 20001},
		external:  map[int32]int32{},
	})
	if len(unmapped) != 0 {
		t.Errorf("endpoints with no external mapping = %+v, want none", unmapped)
	}
}

func newVMPortsTestReconciler(t *testing.T, cfg VMEnvironmentControllerConfig, objs ...client.Object) (*VMEnvironmentReconciler, client.Client) {
	t.Helper()
	scheme := vmPortsTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&aiv1alpha1.VMEnvironment{}).
		WithObjects(objs...).Build()
	return &VMEnvironmentReconciler{
		Client:    c,
		APIReader: c,
		Scheme:    scheme,
		Config:    cfg,
		ports:     &portAllocator{},
	}, c
}

func TestVMPortPoolFindingsRejectsExhaustion(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.L4PortRangeStart, cfg.L4PortRangeEnd = 20000, 20001
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}

	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
	}
	rival := vmTestEnvironment()
	rival.Name, rival.UID = vmTestRivalEnvName, types.UID(vmTestRivalUID)
	rival.Spec.Ports = env.Spec.Ports
	held := map[string]int32{sshPortName: 20000, vmTestPortPostgres: 20001}
	otherLS := desiredVMListenerSet(rival, gw, held)

	r, _ := newVMPortsTestReconciler(t, cfg, gw, otherLS)
	findings, err := r.vmPortPoolFindings(context.Background(), env, cfg)
	if err != nil {
		t.Fatalf("vmPortPoolFindings: %v", err)
	}
	if len(findings) != 1 || findings[0].reason != reasonPortPoolExhausted {
		t.Fatalf("findings = %+v, want one PortPoolExhausted", findings)
	}

	// The environment's own ListenerSet does not count against it.
	own := desiredVMListenerSet(env, gw, held)
	ownedBy(own, env)
	r, _ = newVMPortsTestReconciler(t, cfg, gw, own)
	findings, err = r.vmPortPoolFindings(context.Background(), env, cfg)
	if err != nil {
		t.Fatalf("vmPortPoolFindings with own allocation: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none for the environment's own allocation", findings)
	}
}

func TestVMPortPoolFindingsLeavesSSHOnlyAndHTTPOnlyAlone(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.L4PortRangeStart, cfg.L4PortRangeEnd = 20000, 20000
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	rival := vmTestEnvironment()
	rival.Name, rival.UID = vmTestRivalEnvName, types.UID(vmTestRivalUID)
	otherLS := desiredVMListenerSet(rival, gw, map[string]int32{sshPortName: 20000})
	r, _ := newVMPortsTestReconciler(t, cfg, gw, otherLS)

	sshOnly := vmTestEnvironment()
	findings, err := r.vmPortPoolFindings(context.Background(), sshOnly, cfg)
	if err != nil {
		t.Fatalf("vmPortPoolFindings SSH-only: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("findings for SSH-only = %+v, want none even with a full pool", findings)
	}

	httpOnly := vmTestEnvironment()
	httpOnly.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
	}
	findings, err = r.vmPortPoolFindings(context.Background(), httpOnly, cfg)
	if err != nil {
		t.Fatalf("vmPortPoolFindings HTTP-only: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("findings for HTTP-only = %+v, want none even with a full pool", findings)
	}
}

func TestVMPortPoolFindingsRejectsKindTheClusterDoesNotServe(t *testing.T) {
	cfg := vmPortsTestConfig()
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
	}

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{
		Group: gatewayv1.GroupName, Version: gatewayv1.GroupVersion.Version,
	}})
	for _, kind := range []string{httpRouteKind, listenerSetKind, tcpRouteKind} {
		mapper.Add(schema.GroupVersionKind{
			Group: gatewayv1.GroupName, Version: gatewayv1.GroupVersion.Version, Kind: kind,
		}, meta.RESTScopeNamespace)
	}
	r, _ := newVMPortsTestReconciler(t, cfg)
	r.RESTMapper = mapper

	findings, err := r.vmPortPoolFindings(context.Background(), env, cfg)
	if err != nil {
		t.Fatalf("vmPortPoolFindings: %v", err)
	}
	if len(findings) != 1 || findings[0].reason != reasonNotSupported ||
		!strings.Contains(findings[0].message, udpRouteKind) {
		t.Fatalf("findings = %+v, want one NotSupported naming %s", findings, udpRouteKind)
	}
}

func TestVMPublishRoutesReusesListenerPortsAcrossReconciles(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.L4PortRangeStart, cfg.L4PortRangeEnd = 20000, 20005
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
	}
	r, c := newVMPortsTestReconciler(t, cfg, gw)
	publish := func() map[string]int32 {
		var ports map[string]int32
		err := r.ports.locked(func() error {
			var err error
			ports, _, _, err = r.publishVML4Routes(context.Background(), env, gw, cfg)
			return err
		})
		if err != nil {
			t.Fatalf("publishVML4Routes: %v", err)
		}
		return ports
	}

	first := publish()
	want := map[string]int32{sshPortName: 20000, vmTestPortPostgres: 20001, vmTestPortDNS: 20002}
	for name, port := range want {
		if first[name] != port {
			t.Fatalf("first allocation = %v, want %v", first, want)
		}
	}

	listenerSet := &gatewayv1.ListenerSet{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: env.Namespace, Name: vmListenerSetName(env)}, listenerSet); err != nil {
		t.Fatalf("get ListenerSet: %v", err)
	}
	if len(listenerSet.Spec.Listeners) != 3 {
		t.Fatalf("ListenerSet listeners = %+v, want 3", listenerSet.Spec.Listeners)
	}
	tcpRoute := &gatewayv1.TCPRoute{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: env.Namespace, Name: vmTCPRouteName(env, 20001)}, tcpRoute); err != nil {
		t.Fatalf("get TCPRoute: %v", err)
	}
	if got := *tcpRoute.Spec.Rules[0].BackendRefs[0].Port; got != 5432 {
		t.Errorf("TCPRoute backend port = %d, want guest port 5432", got)
	}
	udpRoute := &gatewayv1.UDPRoute{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: env.Namespace, Name: vmUDPRouteName(env, 20002)}, udpRoute); err != nil {
		t.Fatalf("get UDPRoute: %v", err)
	}
	if got := *udpRoute.Spec.Rules[0].BackendRefs[0].Port; got != 53 {
		t.Errorf("UDPRoute backend port = %d, want guest port 53", got)
	}
	if got := string(listenerSet.Spec.Listeners[0].AllowedRoutes.Kinds[0].Kind); got != tcpRouteKind {
		t.Errorf("ssh listener allowed kind = %q, want %s", got, tcpRouteKind)
	}

	// A stop withdraws endpoints; the allocation must still come back as the
	// same ports on the next pass.
	env.Status.Endpoints = nil
	second := publish()
	for name, port := range want {
		if second[name] != port {
			t.Fatalf("allocation on later pass = %v, want stable %v", second, want)
		}
	}

	// A route left from an earlier allocation of this environment is pruned.
	stale := &gatewayv1.TCPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: vmTCPRouteName(env, 20004), Namespace: env.Namespace, Labels: vmLabels(env.Name),
	}}
	ownedBy(stale, env)
	if err := c.Create(context.Background(), stale); err != nil {
		t.Fatalf("create stale route: %v", err)
	}
	third := publish()
	for name, port := range want {
		if third[name] != port {
			t.Fatalf("allocation after prune = %v, want stable %v", third, want)
		}
	}
	err := c.Get(context.Background(), client.ObjectKeyFromObject(stale), &gatewayv1.TCPRoute{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("stale TCPRoute get err = %v, want NotFound", err)
	}
}

func TestVMPublishRoutesSkipsPortsHeldByPeers(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.L4PortRangeStart, cfg.L4PortRangeEnd = 20000, 20001
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}

	env := vmTestEnvironment()
	env.Spec.SSH = disabledVMSSH()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
	}
	rival := vmTestEnvironment()
	rival.Name, rival.UID, rival.Namespace = vmTestRivalEnvName, types.UID(vmTestRivalUID), "team-b"
	rival.Spec.SSH = disabledVMSSH()
	rival.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
	}
	rivalSet := desiredVMListenerSet(rival, gw, map[string]int32{vmTestPortPostgres: 20000})

	r, _ := newVMPortsTestReconciler(t, cfg, gw, rivalSet)
	var ports map[string]int32
	err := r.ports.locked(func() error {
		var err error
		ports, _, _, err = r.publishVML4Routes(context.Background(), env, gw, cfg)
		return err
	})
	if err != nil {
		t.Fatalf("publishVML4Routes: %v", err)
	}
	if ports[vmTestPortPostgres] != 20001 {
		t.Errorf("allocated port = %d, want the free peer port 20001", ports[vmTestPortPostgres])
	}
}

func TestVMPublishRoutesReservesHeldPortsBeforeNewNames(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.L4PortRangeStart, cfg.L4PortRangeEnd = 20000, 20002
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	env := vmTestEnvironment()
	env.Spec.SSH = disabledVMSSH()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
	}
	r, _ := newVMPortsTestReconciler(t, cfg, gw)
	publish := func() map[string]int32 {
		var ports map[string]int32
		err := r.ports.locked(func() error {
			var err error
			ports, _, _, err = r.publishVML4Routes(context.Background(), env, gw, cfg)
			return err
		})
		if err != nil {
			t.Fatalf("publishVML4Routes: %v", err)
		}
		return ports
	}
	first := publish()
	if first[vmTestPortPostgres] != 20000 {
		t.Fatalf("first allocation = %v, want postgres 20000", first)
	}

	// A new declaration placed before postgres must not take its held port.
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
	}
	second := publish()
	if second[vmTestPortPostgres] != 20000 || second[vmTestPortDNS] != 20001 {
		t.Fatalf("reordered allocation = %v, want postgres 20000 and dns 20001", second)
	}
}

func TestVMPublishRoutesPrunesRouteWhoseProtocolChanged(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.L4PortRangeStart, cfg.L4PortRangeEnd = 20000, 20001
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	env := vmTestEnvironment()
	env.Spec.SSH = disabledVMSSH()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
	}
	r, c := newVMPortsTestReconciler(t, cfg, gw)
	publish := func() map[string]int32 {
		var ports map[string]int32
		err := r.ports.locked(func() error {
			var err error
			ports, _, _, err = r.publishVML4Routes(context.Background(), env, gw, cfg)
			return err
		})
		if err != nil {
			t.Fatalf("publishVML4Routes: %v", err)
		}
		return ports
	}
	first := publish()
	if first[vmTestPortDNS] != 20000 {
		t.Fatalf("first allocation = %v, want dns 20000", first)
	}

	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 53},
	}
	second := publish()
	if second[vmTestPortDNS] != 20000 {
		t.Fatalf("allocation after protocol change = %v, want dns 20000", second)
	}
	err := c.Get(context.Background(), client.ObjectKey{
		Namespace: env.Namespace, Name: vmUDPRouteName(env, 20000),
	}, &gatewayv1.UDPRoute{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("stale UDPRoute get err = %v, want NotFound", err)
	}
	if err := c.Get(context.Background(), client.ObjectKey{
		Namespace: env.Namespace, Name: vmTCPRouteName(env, 20000),
	}, &gatewayv1.TCPRoute{}); err != nil {
		t.Errorf("get TCPRoute after protocol change: %v", err)
	}
}

func TestVMPublishRoutesFailsWhenPoolIsFull(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.L4PortRangeStart, cfg.L4PortRangeEnd = 20000, 20000
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	env := vmTestEnvironment()
	env.Spec.SSH = disabledVMSSH()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
	}

	rival := vmTestEnvironment()
	rival.Name, rival.UID, rival.Namespace = vmTestRivalEnvName, types.UID(vmTestRivalUID), "team-b"
	rival.Spec.SSH = disabledVMSSH()
	rival.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
	}
	rivalSet := desiredVMListenerSet(rival, gw, map[string]int32{vmTestPortPostgres: 20000})

	r, _ := newVMPortsTestReconciler(t, cfg, gw, rivalSet)
	err := r.ports.locked(func() error {
		_, _, _, err := r.publishVML4Routes(context.Background(), env, gw, cfg)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "no free port") {
		t.Fatalf("publishVML4Routes err = %v, want no free port", err)
	}
}

func TestVMFindingsMessageBoundsLargeInput(t *testing.T) {
	if got := vmFindingsMessage(nil); got != "" {
		t.Fatalf("vmFindingsMessage(nil) = %q, want empty", got)
	}

	findings := make([]vmSpecFinding, 0, 200)
	for i := range 200 {
		findings = append(findings, vmSpecFinding{
			reason:  reasonPortNameInvalid,
			message: fmt.Sprintf("%s finding %d", strings.Repeat("x", 100), i),
		})
	}
	got := vmFindingsMessage(findings)
	if len(got) > vmFindingsMessageLimit {
		t.Fatalf("message length = %d, want at most %d", len(got), vmFindingsMessageLimit)
	}
	if !strings.HasPrefix(got, findings[0].message) {
		t.Errorf("message does not start with the first finding: %.80q", got)
	}
	if !strings.Contains(got, "; and ") {
		t.Errorf("message does not name the omitted findings: %.80q", got)
	}
	if !utf8.ValidString(got) {
		t.Errorf("message is not valid UTF-8")
	}

	// A single finding larger than the limit is cut on a rune boundary.
	huge := vmSpecFinding{reason: reasonPortNameInvalid, message: strings.Repeat("界", vmFindingsMessageLimit)}
	got = vmFindingsMessage([]vmSpecFinding{huge})
	if len(got) > vmFindingsMessageLimit {
		t.Fatalf("truncated message length = %d, want at most %d", len(got), vmFindingsMessageLimit)
	}
	if !utf8.ValidString(got) || got == "" || !strings.HasPrefix(huge.message, got) {
		t.Errorf("truncated message is invalid: len=%d valid=%v", len(got), utf8.ValidString(got))
	}

	got = vmFindingsMessage([]vmSpecFinding{huge, {reason: reasonPortNameInvalid, message: "second"}})
	if len(got) > vmFindingsMessageLimit {
		t.Fatalf("truncated message with suffix length = %d, want at most %d", len(got), vmFindingsMessageLimit)
	}
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "; and 1 more") {
		t.Errorf("truncated message suffix missing: %.30q", got)
	}
}

// vmPublishedL4RouteFor builds one published route entry carrying the gateway's
// verdict for its listener.
func vmPublishedL4RouteFor(env *aiv1alpha1.VMEnvironment, name string, port int32, kind string,
	accepted bool, reason, message string,
) vmPublishedL4Route {
	ref := gatewayv1.ParentReference{
		Group:       ptr(gatewayv1.Group(gatewayAPIGroup)),
		Kind:        ptr(gatewayv1.Kind(listenerSetKind)),
		Namespace:   ptr(gatewayv1.Namespace(env.Namespace)),
		Name:        gatewayv1.ObjectName(vmListenerSetName(env)),
		SectionName: ptr(gatewayv1.SectionName(l4ListenerName(name, gatewayv1.TCPProtocolType, port))),
	}
	routeName := vmTCPRouteName(env, port)
	if kind == udpRouteKind {
		routeName = vmUDPRouteName(env, port)
	}
	return vmPublishedL4Route{
		name: name, port: port,
		route: publishedRoute{
			kind: kind, name: routeName, generation: 1,
			parents:         gatewayRouteParents(ref, 1, accepted, reason, message),
			parentKind:      listenerSetKind,
			parentName:      vmListenerSetName(env),
			parentNamespace: env.Namespace,
		},
	}
}

func TestVML4RouteStatePublishesReadyListenersOnly(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.GatewayDataplaneNamespace = "gateway-system"
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	gw.Status.Addresses = []gatewayv1.GatewayStatusAddress{{Value: "10.66.3.100"}}
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53}}
	dataplane := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gateway-dataplane", Namespace: cfg.GatewayDataplaneNamespace,
			Labels: map[string]string{
				gatewayDataplaneNameLabel:      cfg.GatewayName,
				gatewayDataplaneNamespaceLabel: cfg.GatewayNamespace,
			},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{
				{Name: "ssh", Protocol: corev1.ProtocolTCP, Port: 20000, NodePort: 31000},
			},
		},
	}
	r, _ := newVMPortsTestReconciler(t, cfg, gw, dataplane)
	ports := map[string]int32{sshPortName: 20000, vmTestPortDNS: 20001}
	wantSSH := "ssh://" + vmGuestUser + "@10.66.3.100:31000"

	// SSH is accepted while UDP still awaits acceptance: SSH keeps its address
	// and RouteReady reports the UDP route.
	published := []vmPublishedL4Route{
		vmPublishedL4RouteFor(env, sshPortName, 20000, tcpRouteKind, true, "", ""),
		vmPublishedL4RouteFor(env, vmTestPortDNS, 20001, udpRouteKind, false, "Pending", "waiting for acceptance"),
	}
	state, err := r.vmL4RouteState(context.Background(), env, cfg, gw, "10.66.3.100", ports, nil, published, r.ports)
	if err != nil {
		t.Fatalf("vmL4RouteState: %v", err)
	}
	if state.ready || state.reason != reasonGatewayNotAccepted {
		t.Fatalf("state ready=%v reason=%q, want false/%s", state.ready, state.reason, reasonGatewayNotAccepted)
	}
	if state.address != wantSSH || state.listenerPort != 20000 {
		t.Errorf("SSH address = %q/%d, want %q/20000", state.address, state.listenerPort, wantSSH)
	}
	if got, ok := state.ports[sshPortName]; !ok || got != 20000 {
		t.Errorf("published ports = %v, want ssh 20000", state.ports)
	}
	if _, ok := state.ports[vmTestPortDNS]; ok {
		t.Errorf("unaccepted UDP listener was published: %v", state.ports)
	}
	if _, ok := state.external[20001]; ok {
		t.Errorf("unaccepted UDP listener has an external port: %v", state.external)
	}

	// Both routes accepted, but the dataplane Service has no nodePort for UDP
	// yet: UDP is withheld and SSH still publishes.
	published = []vmPublishedL4Route{
		vmPublishedL4RouteFor(env, sshPortName, 20000, tcpRouteKind, true, "", ""),
		vmPublishedL4RouteFor(env, vmTestPortDNS, 20001, udpRouteKind, true, "", ""),
	}
	state, err = r.vmL4RouteState(context.Background(), env, cfg, gw, "10.66.3.100", ports, nil, published, r.ports)
	if err != nil {
		t.Fatalf("vmL4RouteState with missing nodePort: %v", err)
	}
	if state.ready || state.reason != reasonGatewayNotReady || !strings.Contains(state.message, "exposes no nodePort") {
		t.Fatalf("state ready=%v reason=%q message=%q, want false/%s with nodePort message",
			state.ready, state.reason, state.message, reasonGatewayNotReady)
	}
	if state.address != wantSSH {
		t.Errorf("SSH address = %q, want %q", state.address, wantSSH)
	}
	if _, ok := state.ports[vmTestPortDNS]; ok {
		t.Errorf("listener without a nodePort was published: %v", state.ports)
	}
	if state.external[20000] != 31000 {
		t.Errorf("SSH external port = %d, want 31000", state.external[20000])
	}
}

func TestVMPublishRoutesToleratesMissingTCPRouteForOptionalSSH(t *testing.T) {
	cfg := vmPortsTestConfig()
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
	}
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: gatewayv1.GroupName, Kind: tcpRouteKind}}
	isTCPRoute := func(obj client.Object) bool {
		_, ok := obj.(*gatewayv1.TCPRoute)
		return ok
	}
	scheme := vmPortsTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption,
		) error {
			if isTCPRoute(obj) {
				return noMatch
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if isTCPRoute(obj) {
				return noMatch
			}
			return cl.Create(ctx, obj, opts...)
		},
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*gatewayv1.TCPRouteList); ok {
				return noMatch
			}
			return cl.List(ctx, list, opts...)
		},
	}).Build()
	r := &VMEnvironmentReconciler{Client: c, APIReader: c, Scheme: scheme, Config: cfg, ports: &portAllocator{}}

	var (
		ports     map[string]int32
		published []vmPublishedL4Route
	)
	err := r.ports.locked(func() error {
		var err error
		ports, _, published, err = r.publishVML4Routes(context.Background(), env, gw, cfg)
		return err
	})
	if err != nil {
		t.Fatalf("publish without TCPRoute: %v", err)
	}
	for i := range published {
		if published[i].name == sshPortName {
			if published[i].err == nil || !meta.IsNoMatchError(published[i].err) {
				t.Fatalf("ssh route entry err = %v, want NoKindMatch", published[i].err)
			}
			continue
		}
		// The fake client runs no gateway controller, so stamp the verdict the
		// gateway would write for the UDP route that was published.
		published[i].route = vmPublishedL4RouteFor(env, published[i].name,
			ports[published[i].name], udpRouteKind, true, "", "").route
	}
	ready, first := vmL4ListenerStates(published, nil)
	if !ready[vmTestPortDNS] || ready[sshPortName] {
		t.Fatalf("ready listeners = %v, want dns only", ready)
	}
	if first == nil || first.reason != reasonGatewayAPINotInstalled {
		t.Fatalf("first failure = %+v, want %s", first, reasonGatewayAPINotInstalled)
	}
	udpRoute := &gatewayv1.UDPRoute{}
	if err := c.Get(context.Background(), client.ObjectKey{
		Namespace: env.Namespace, Name: vmUDPRouteName(env, ports[vmTestPortDNS]),
	}, udpRoute); err != nil {
		t.Fatalf("get UDPRoute: %v", err)
	}

	// An explicit TCP application port on the missing kind is reported as that
	// listener's failure, not as an error that drops the rest of the pass.
	explicit := vmTestEnvironment()
	explicit.Spec.SSH = disabledVMSSH()
	explicit.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
	}
	var explicitPublished []vmPublishedL4Route
	err = r.ports.locked(func() error {
		var err error
		_, _, explicitPublished, err = r.publishVML4Routes(context.Background(), explicit, gw, cfg)
		return err
	})
	if err != nil {
		t.Fatalf("publish with explicit TCP port: %v", err)
	}
	if len(explicitPublished) != 1 || explicitPublished[0].err == nil ||
		!meta.IsNoMatchError(explicitPublished[0].err) {
		t.Fatalf("explicit TCP entry = %+v, want one NoKindMatch failure", explicitPublished)
	}
	ready, first = vmL4ListenerStates(explicitPublished, nil)
	if len(ready) != 0 || first == nil || first.reason != reasonGatewayAPINotInstalled {
		t.Fatalf("explicit TCP state = ready %v first %+v, want none and %s",
			ready, first, reasonGatewayAPINotInstalled)
	}
}

func TestVMPublishRoutesKeepsOtherListenersWhenRouteWriteFails(t *testing.T) {
	cfg := vmPortsTestConfig()
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{
		{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
		{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
	}
	writeErr := errors.New("UDPRoute write failed")
	scheme := vmPortsTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*gatewayv1.UDPRoute); ok {
				return writeErr
			}
			return cl.Create(ctx, obj, opts...)
		},
	}).Build()
	r := &VMEnvironmentReconciler{Client: c, APIReader: c, Scheme: scheme, Config: cfg, ports: &portAllocator{}}

	var (
		ports     map[string]int32
		published []vmPublishedL4Route
	)
	err := r.ports.locked(func() error {
		var err error
		ports, _, published, err = r.publishVML4Routes(context.Background(), env, gw, cfg)
		return err
	})
	if err != nil {
		t.Fatalf("publishVML4Routes: %v", err)
	}
	for i := range published {
		switch published[i].name {
		case vmTestPortDNS:
			if !errors.Is(published[i].err, writeErr) {
				t.Fatalf("dns route entry err = %v, want the write error", published[i].err)
			}
		default:
			published[i].route = vmPublishedL4RouteFor(env, published[i].name,
				ports[published[i].name], tcpRouteKind, true, "", "").route
		}
	}
	ready, first := vmL4ListenerStates(published, nil)
	if !ready[sshPortName] || !ready[vmTestPortPostgres] || ready[vmTestPortDNS] {
		t.Fatalf("ready listeners = %v, want ssh and postgres only", ready)
	}
	if first == nil || first.reason != reasonRouteCreateFailed || !strings.Contains(first.message, writeErr.Error()) {
		t.Fatalf("first failure = %+v, want %s with the write error", first, reasonRouteCreateFailed)
	}
	tcpRoute := &gatewayv1.TCPRoute{}
	if err := c.Get(context.Background(), client.ObjectKey{
		Namespace: env.Namespace, Name: vmTCPRouteName(env, ports[vmTestPortPostgres]),
	}, tcpRoute); err != nil {
		t.Fatalf("get TCPRoute: %v", err)
	}
}
