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
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	vmTestGatewayNamespace   = "gateway-system"
	vmTestGatewayIP          = "10.66.3.100"
	vmTestSSHEndpoint        = "ssh://user@10.66.3.100:31000"
	vmTestPortWeb            = "web"
	vmTestPortPostgres       = "postgres"
	vmTestPortDNS            = "dns"
	vmTestInvalidPortName    = "web_metrics"
	vmTestInvalidPortMessage = "not a valid Service port name"
	vmTestHTTPHost           = "1.2.3.4:80"
	vmTestRivalEnvName       = "rival"
	vmTestRivalUID           = "rival-uid"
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
			ports:       []aiv1alpha1.PortSpec{{Name: vmTestInvalidPortName, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}},
			wantReasons: []string{reasonPortNameInvalid},
			wantMessage: vmTestInvalidPortMessage,
		},
		{
			name:        "name longer than a Service port name",
			ports:       []aiv1alpha1.PortSpec{{Name: "http-metrics-exporter", Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}},
			wantReasons: []string{reasonPortNameInvalid},
			wantMessage: vmTestInvalidPortMessage,
		},
		{
			name:        "numeric-only Service port name",
			ports:       []aiv1alpha1.PortSpec{{Name: "8080", Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}},
			wantReasons: []string{reasonPortNameInvalid},
			wantMessage: vmTestInvalidPortMessage,
		},
		{
			name:  "fifteen-character Service port name is valid",
			ports: []aiv1alpha1.PortSpec{{Name: "http-metrics-ex", Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}},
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
		{Name: testMetricsPortName, ContainerPort: 9090},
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
	cfg.GatewayDataplaneNamespace = vmTestGatewayNamespace
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	gw.Status.Addresses = []gatewayv1.GatewayStatusAddress{{Value: vmTestGatewayIP}}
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
				{Name: sshPortName, Protocol: corev1.ProtocolTCP, Port: 20000, NodePort: 31000},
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
	state, err := r.vmL4RouteState(context.Background(), env, cfg, gw, vmTestGatewayIP, ports, nil, published, r.ports)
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
	state, err = r.vmL4RouteState(context.Background(), env, cfg, gw, vmTestGatewayIP, ports, nil, published, r.ports)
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

func vmTestDataplaneService(cfg VMEnvironmentControllerConfig, svcType corev1.ServiceType, ports []corev1.ServicePort) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "vm-gateway-dataplane", Namespace: cfg.GatewayDataplaneNamespace,
			Labels: map[string]string{
				gatewayDataplaneNameLabel:      cfg.GatewayName,
				gatewayDataplaneNamespaceLabel: cfg.GatewayNamespace,
			},
		},
		Spec: corev1.ServiceSpec{Type: svcType, Ports: ports},
	}
}

func TestVML4ListenerStatesReportsFirstFailureInListenerOrder(t *testing.T) {
	env := vmTestEnvironment()
	writeErr := errors.New("TCPRoute write failed")
	published := []vmPublishedL4Route{
		{name: sshPortName, port: 20000, err: writeErr},
		vmPublishedL4RouteFor(env, vmTestPortPostgres, 20001, tcpRouteKind, true, "", ""),
	}
	ready, first := vmL4ListenerStates(published, map[string]string{vmTestPortPostgres: "listener conflict"})
	if len(ready) != 0 {
		t.Fatalf("ready listeners = %v, want none", ready)
	}
	if first == nil || first.reason != reasonRouteCreateFailed || !strings.Contains(first.message, writeErr.Error()) {
		t.Fatalf("first failure = %+v, want %s with the write error", first, reasonRouteCreateFailed)
	}
}

func TestVMExternalPortsStrictRequiresKnownDataplane(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.GatewayDataplaneNamespace = vmTestGatewayNamespace
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	ports := map[int32]corev1.Protocol{20001: corev1.ProtocolTCP}
	scheme := vmPortsTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	allocator := &portAllocator{}

	if _, err := allocator.externalPortsStrict(context.Background(), c, cfg.portPool(), gw, ports); err == nil || !strings.Contains(err.Error(), "no dataplane Service") {
		t.Fatalf("strict mapping with no dataplane Service: err = %v, want no-dataplane error", err)
	}
	_, missing, err := allocator.externalPortsPartialStrict(context.Background(), c, cfg.portPool(), gw, ports)
	if err != nil || len(missing) != 1 || !strings.Contains(missing[20001], "no dataplane Service") {
		t.Fatalf("strict partial with no dataplane Service: missing = %v err = %v", missing, err)
	}
	external, err := allocator.externalPorts(context.Background(), c, cfg.portPool(), gw, ports)
	if err != nil || external[20001] != 20001 {
		t.Fatalf("non-strict mapping with no dataplane Service: external = %v err = %v, want identity", external, err)
	}
	unconfigured := cfg
	unconfigured.GatewayDataplaneNamespace = ""
	external, err = allocator.externalPortsStrict(context.Background(), c, unconfigured.portPool(), gw, ports)
	if err != nil || external[20001] != 20001 {
		t.Fatalf("strict mapping without dataplane discovery: external = %v err = %v, want identity", external, err)
	}

	if err := c.Create(context.Background(), vmTestDataplaneService(cfg, corev1.ServiceTypeLoadBalancer,
		[]corev1.ServicePort{{Name: DefaultEndpointPortName, Port: 80, Protocol: corev1.ProtocolTCP}})); err != nil {
		t.Fatalf("create LoadBalancer dataplane: %v", err)
	}
	if _, err := allocator.externalPortsStrict(context.Background(), c, cfg.portPool(), gw, ports); err == nil ||
		!strings.Contains(err.Error(), "no dataplane Service") {
		t.Fatalf("strict mapping with a LoadBalancer exposing no listener port: err = %v, want no-dataplane error", err)
	}

	// A LoadBalancer dataplane keeps the identity only for the listener port and
	// protocol it actually exposes.
	dataplane := &corev1.Service{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: cfg.GatewayDataplaneNamespace, Name: "vm-gateway-dataplane"}, dataplane); err != nil {
		t.Fatalf("get LoadBalancer dataplane: %v", err)
	}
	dataplane.Spec.Ports = append(dataplane.Spec.Ports,
		corev1.ServicePort{Name: "tcp-20001", Port: 20001, Protocol: corev1.ProtocolTCP})
	if err := c.Update(context.Background(), dataplane); err != nil {
		t.Fatalf("update LoadBalancer dataplane: %v", err)
	}
	external, err = allocator.externalPortsStrict(context.Background(), c, cfg.portPool(), gw, ports)
	if err != nil || external[20001] != 20001 {
		t.Fatalf("strict mapping with a matching LoadBalancer port: external = %v err = %v, want identity", external, err)
	}
	_, missing, err = allocator.externalPortsPartialStrict(context.Background(), c, cfg.portPool(), gw,
		map[int32]corev1.Protocol{20001: corev1.ProtocolTCP, 20002: corev1.ProtocolTCP})
	if err != nil || missing[20002] == "" || missing[20001] != "" {
		t.Fatalf("strict partial with only one exposed port: missing = %v err = %v", missing, err)
	}
	_, missing, err = allocator.externalPortsPartialStrict(context.Background(), c, cfg.portPool(), gw,
		map[int32]corev1.Protocol{20001: corev1.ProtocolUDP})
	if err != nil || !strings.Contains(missing[20001], "no dataplane Service") {
		t.Fatalf("strict partial with a protocol mismatch: missing = %v err = %v", missing, err)
	}
}

func TestVML4RouteStateWithholdsListenerUntilDataplaneIsKnown(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.GatewayDataplaneNamespace = vmTestGatewayNamespace
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	gw.Status.Addresses = []gatewayv1.GatewayStatusAddress{{Value: vmTestGatewayIP}}
	env := vmTestEnvironment()
	r, c := newVMPortsTestReconciler(t, cfg, gw)
	ports := map[string]int32{sshPortName: 20000}
	published := []vmPublishedL4Route{
		vmPublishedL4RouteFor(env, sshPortName, 20000, tcpRouteKind, true, "", ""),
	}
	state, err := r.vmL4RouteState(context.Background(), env, cfg, gw, vmTestGatewayIP, ports, nil, published, r.ports)
	if err != nil {
		t.Fatalf("vmL4RouteState without dataplane: %v", err)
	}
	if state.ready || state.reason != reasonGatewayNotReady || !strings.Contains(state.message, "no dataplane Service") {
		t.Fatalf("state ready=%v reason=%q message=%q, want false/%s with no-dataplane message",
			state.ready, state.reason, state.message, reasonGatewayNotReady)
	}
	if state.address != "" || len(state.ports) != 0 || len(state.external) != 0 {
		t.Fatalf("withheld listener was published: address=%q ports=%v external=%v",
			state.address, state.ports, state.external)
	}

	if err := c.Create(context.Background(), vmTestDataplaneService(cfg, corev1.ServiceTypeLoadBalancer,
		[]corev1.ServicePort{{Name: sshPortName, Port: 20000, Protocol: corev1.ProtocolTCP}})); err != nil {
		t.Fatalf("create LoadBalancer dataplane: %v", err)
	}
	state, err = r.vmL4RouteState(context.Background(), env, cfg, gw, vmTestGatewayIP, ports, nil, published, r.ports)
	if err != nil {
		t.Fatalf("vmL4RouteState with dataplane: %v", err)
	}
	want := "ssh://" + vmGuestUser + "@10.66.3.100:20000"
	if !state.ready || state.reason != reasonPublished || state.address != want || state.external[20000] != 20000 {
		t.Fatalf("state ready=%v reason=%q address=%q external=%v, want ready with %q",
			state.ready, state.reason, state.address, state.external, want)
	}
}

func TestVMAppHTTPRouteWithholdsAddressUntilDataplaneIsKnown(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.GatewayDataplaneNamespace = vmTestGatewayNamespace
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	gw.Status.Addresses = []gatewayv1.GatewayStatusAddress{{Value: vmTestGatewayIP}}
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}}
	scheme := vmPortsTestScheme(t)
	route := desiredVMAppHTTPRoute(env, gw)
	route.Generation = 1
	route.Status.Parents = gatewayRouteParents(gatewayParentRef(gw), 1, true, "", "")
	if err := controllerutil.SetControllerReference(env, route, scheme); err != nil {
		t.Fatalf("set route owner: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw, route).Build()
	r := &VMEnvironmentReconciler{Client: c, APIReader: c, Scheme: scheme, Config: cfg, ports: &portAllocator{}}

	state, err := r.reconcileVMAppHTTPRoute(context.Background(), env, cfg)
	if err != nil {
		t.Fatalf("reconcileVMAppHTTPRoute without dataplane: %v", err)
	}
	if state.ready || state.reason != reasonGatewayNotReady || !strings.Contains(state.message, "no dataplane Service") {
		t.Fatalf("state ready=%v reason=%q message=%q, want false/%s with no-dataplane message",
			state.ready, state.reason, state.message, reasonGatewayNotReady)
	}
	if state.httpHost != "" {
		t.Fatalf("withheld HTTP route published host %q", state.httpHost)
	}

	if err := c.Create(context.Background(), vmTestDataplaneService(cfg, corev1.ServiceTypeLoadBalancer,
		[]corev1.ServicePort{{Name: DefaultEndpointPortName, Port: 80, Protocol: corev1.ProtocolTCP}})); err != nil {
		t.Fatalf("create LoadBalancer dataplane: %v", err)
	}
	state, err = r.reconcileVMAppHTTPRoute(context.Background(), env, cfg)
	if err != nil {
		t.Fatalf("reconcileVMAppHTTPRoute with dataplane: %v", err)
	}
	wantHost := fmt.Sprintf("10.66.3.100:%d", cfg.HTTPPort)
	if !state.ready || state.reason != reasonPublished || state.httpHost != wantHost || state.httpPort != cfg.HTTPPort {
		t.Fatalf("state ready=%v reason=%q host=%q port=%d, want ready with %q",
			state.ready, state.reason, state.httpHost, state.httpPort, wantHost)
	}
}

func TestVMReserveL4PortsBlocksStartOnRouteWriteFailure(t *testing.T) {
	cfg := vmPortsTestConfig()
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	env := vmTestEnvironment()
	env.Spec.SSH = disabledVMSSH()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432}}
	writeErr := errors.New("TCPRoute write failed")
	scheme := vmPortsTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*gatewayv1.TCPRoute); ok {
				return writeErr
			}
			return cl.Create(ctx, obj, opts...)
		},
	}).Build()
	r := &VMEnvironmentReconciler{Client: c, APIReader: c, Scheme: scheme, Config: cfg, ports: &portAllocator{}}

	findings, unavailable, err := r.reserveVML4Ports(context.Background(), env, cfg)
	if !errors.Is(err, writeErr) || len(findings) != 0 || unavailable.message != "" {
		t.Fatalf("reserve with failed route write: findings=%v unavailable=%+v err=%v, want the write error",
			findings, unavailable, err)
	}

	desired := env.DeepCopy()
	desired.Status.Endpoints = []aiv1alpha1.Endpoint{{
		Name: vmTestPortPostgres, Address: "10.66.3.100:20000", ListenerPort: 20000,
	}}
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, true, reasonPublished, "published")
	result, handled, gateErr := r.gateVMAppL4Ports(context.Background(), env, desired, nil, nil, nil, cfg, time.Now())
	if !handled || !errors.Is(gateErr, writeErr) || result.RequeueAfter != 0 {
		t.Fatalf("gate: handled=%v err=%v result=%+v, want the write error", handled, gateErr, result)
	}
	if len(desired.Status.Endpoints) != 0 {
		t.Fatalf("step failure kept endpoints: %v", desired.Status.Endpoints)
	}
	route := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionRouteReady)
	if route == nil || route.Status != metav1.ConditionFalse || route.Reason != reasonReconcileFailed {
		t.Fatalf("RouteReady = %+v, want False/%s", route, reasonReconcileFailed)
	}
}

func TestVMReserveL4PortsExemptsOptionalSSHWithoutTCPRouteKind(t *testing.T) {
	cfg := vmPortsTestConfig()
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53}}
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

	findings, unavailable, err := r.reserveVML4Ports(context.Background(), env, cfg)
	if err != nil || len(findings) != 0 || unavailable.message != "" {
		t.Fatalf("reserve with optional SSH on missing TCPRoute: findings=%v unavailable=%+v err=%v, want success",
			findings, unavailable, err)
	}
}

func TestVMGateAppL4PortsRequeuesPendingWhenGatewayUnavailable(t *testing.T) {
	cfg := vmPortsTestConfig()
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432}}
	scheme := vmPortsTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &VMEnvironmentReconciler{Client: c, APIReader: c, Scheme: scheme, Config: cfg, ports: &portAllocator{}}
	desired := env.DeepCopy()
	desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhaseRunning}
	desired.Status.Endpoints = []aiv1alpha1.Endpoint{{
		Name: sshPortName, Address: "ssh://user@10.66.3.100:20000", ListenerPort: 20000,
	}}
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, true, reasonPublished, "published")
	desired.Status.Stopping = true

	result, handled, err := r.gateVMAppL4Ports(context.Background(), env, desired, nil, nil, nil, cfg, time.Now())
	if err != nil || !handled || result.RequeueAfter != vmPollInterval {
		t.Fatalf("gate without Gateway: result=%+v handled=%v err=%v, want requeue without error",
			result, handled, err)
	}
	if desired.Status.Stopping {
		t.Fatal("gate kept Stopping=true after observing the instance is gone")
	}
	if desired.Status.Phase == nil || desired.Status.Phase.Name != aiv1alpha1.VMPhasePending ||
		desired.Status.Phase.Reason != reasonGatewayNotFound {
		t.Fatalf("phase = %+v, want Pending/%s", desired.Status.Phase, reasonGatewayNotFound)
	}
	if len(desired.Status.Endpoints) != 0 {
		t.Fatalf("unavailable Gateway kept endpoints: %v", desired.Status.Endpoints)
	}
	route := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionRouteReady)
	if route == nil || route.Status != metav1.ConditionFalse || route.Reason != reasonGatewayNotFound {
		t.Fatalf("RouteReady = %+v, want False/%s", route, reasonGatewayNotFound)
	}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: env.Namespace, Name: env.Name}, newVirtualMachineObject()); !apierrors.IsNotFound(err) {
		t.Fatalf("gate wrote a VM while the Gateway was unavailable: err=%v", err)
	}
}

func TestVMReserveL4PortsOmitsOptionalSSHWithoutTCPRouteKind(t *testing.T) {
	cfg := vmPortsTestConfig()
	cfg.L4PortRangeStart, cfg.L4PortRangeEnd = 20000, 20000
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: cfg.GatewayName, Namespace: cfg.GatewayNamespace}}
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53}}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{
		Group: gatewayv1.GroupName, Version: gatewayv1.GroupVersion.Version,
	}})
	for _, kind := range []string{httpRouteKind, listenerSetKind, udpRouteKind} {
		mapper.Add(schema.GroupVersionKind{
			Group: gatewayv1.GroupName, Version: gatewayv1.GroupVersion.Version, Kind: kind,
		}, meta.RESTScopeNamespace)
	}
	r, _ := newVMPortsTestReconciler(t, cfg, gw)
	r.RESTMapper = mapper

	// Only one pool port is free: requiring a port for the unroutable SSH
	// listener would report PortPoolExhausted before the SSH exemption can run.
	findings, err := r.vmPortPoolFindings(context.Background(), env, cfg)
	if err != nil || len(findings) != 0 {
		t.Fatalf("vmPortPoolFindings with optional SSH on missing TCPRoute: findings=%v err=%v", findings, err)
	}
	findings, unavailable, err := r.reserveVML4Ports(context.Background(), env, cfg)
	if err != nil || len(findings) != 0 || unavailable.message != "" {
		t.Fatalf("reserve with optional SSH on missing TCPRoute: findings=%v unavailable=%+v err=%v",
			findings, unavailable, err)
	}

	var (
		ports     map[string]int32
		published []vmPublishedL4Route
	)
	err = r.ports.locked(func() error {
		var err error
		ports, _, published, err = r.publishVML4Routes(context.Background(), env, gw, cfg)
		return err
	})
	if err != nil {
		t.Fatalf("publish without TCPRoute: %v", err)
	}
	if len(ports) != 1 || ports[vmTestPortDNS] != 20000 {
		t.Fatalf("allocated ports = %v, want only dns at 20000", ports)
	}
	var sshErr error
	for i := range published {
		if published[i].name == sshPortName {
			sshErr = published[i].err
			continue
		}
		published[i].route = vmPublishedL4RouteFor(env, published[i].name,
			ports[published[i].name], udpRouteKind, true, "", "").route
	}
	if sshErr == nil || !meta.IsNoMatchError(sshErr) {
		t.Fatalf("SSH published error = %v, want NoKindMatch", sshErr)
	}
	ready, first := vmL4ListenerStates(published, nil)
	if !ready[vmTestPortDNS] || ready[sshPortName] {
		t.Fatalf("ready listeners = %v, want dns only", ready)
	}
	if first == nil || first.reason != reasonGatewayAPINotInstalled {
		t.Fatalf("first failure = %+v, want %s", first, reasonGatewayAPINotInstalled)
	}
}

func TestVMNetworkGateSkipsPreStartReservationForLiveGuest(t *testing.T) {
	cfg := vmPortsTestConfig()
	scheme := vmPortsTestScheme(t)
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432}}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &VMEnvironmentReconciler{Client: c, APIReader: c, Scheme: scheme, Config: cfg, ports: &portAllocator{}}
	platform := vmPlatformState{ready: true, reason: reasonReady, message: "The platform is ready"}
	now := time.Now()

	runningVM := newVirtualMachineForGuest(env, true, nil, nil, nil, nil, false)
	desired := env.DeepCopy()
	desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhaseRunning}
	desired.Status.Endpoints = []aiv1alpha1.Endpoint{{
		Name: sshPortName, Address: vmTestSSHEndpoint, ListenerPort: 20000,
	}}
	_, result, handled, err := r.reconcileVMNetworkGate(context.Background(), env, desired, platform, nil,
		runningVM, nil, cfg, now)
	if err != nil || handled || result.RequeueAfter != 0 {
		t.Fatalf("running guest network gate: result=%+v handled=%v err=%v, want pass to continue",
			result, handled, err)
	}
	if desired.Status.Phase == nil || desired.Status.Phase.Name != aiv1alpha1.VMPhaseRunning {
		t.Fatalf("phase = %+v, want Running for a live guest", desired.Status.Phase)
	}
	if len(desired.Status.Endpoints) != 1 {
		t.Fatalf("running guest endpoints = %v, want them retained", desired.Status.Endpoints)
	}

	// A stopped record is a real start, so it still goes through the gate: the
	// test fake has no Gateway, making the gate report Pending and requeue.
	stoppedVM := newVirtualMachineForGuest(env, false, nil, nil, nil, nil, false)
	desired = env.DeepCopy()
	_, result, handled, err = r.reconcileVMNetworkGate(context.Background(), env, desired, platform, nil,
		stoppedVM, nil, cfg, now)
	if err != nil || !handled || result.RequeueAfter != vmPollInterval {
		t.Fatalf("start network gate: result=%+v handled=%v err=%v, want Pending requeue",
			result, handled, err)
	}
	if desired.Status.Phase == nil || desired.Status.Phase.Name != aiv1alpha1.VMPhasePending {
		t.Fatalf("start phase = %+v, want Pending", desired.Status.Phase)
	}
}

func TestVMConflictQuarantinesRestartStopHalf(t *testing.T) {
	scheme := vmPortsTestScheme(t)
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}}
	requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	env.Annotations = map[string]string{vmRestartRequestedAnnotation: requested.Format(time.RFC3339)}
	env.Status.Endpoints = []aiv1alpha1.Endpoint{{
		Name: sshPortName, Address: vmTestSSHEndpoint, ListenerPort: 20000,
	}}
	vm := newVirtualMachineForGuest(env, true, nil, nil, nil, nil, false)
	if err := controllerutil.SetControllerReference(env, vm, scheme); err != nil {
		t.Fatalf("set VM owner: %v", err)
	}
	foreign := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: vmHTTPRouteName(env), Namespace: env.Namespace,
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vm, foreign).Build()
	r := &VMEnvironmentReconciler{Client: c, APIReader: c, Scheme: scheme}
	image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
	desired := env.DeepCopy()
	now := time.Now()
	handled, err := r.vmSpecGate(context.Background(), env, desired, image, vm, nil, nil, nil, nil,
		VMEnvironmentControllerConfig{StopGrace: time.Second}, now)
	if err != nil || !handled {
		t.Fatalf("vmSpecGate: handled=%v err=%v, want the conflict to stop the pass", handled, err)
	}
	accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
	if accepted == nil || accepted.Status != metav1.ConditionFalse || accepted.Reason != vmReasonNameConflict {
		t.Fatalf("Accepted = %+v, want False/%s", accepted, vmReasonNameConflict)
	}
	if desired.Status.Phase == nil || desired.Status.Phase.Name != aiv1alpha1.VMPhaseFailed {
		t.Fatalf("phase = %+v, want Failed", desired.Status.Phase)
	}
	stored := newVirtualMachineObject()
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: env.Namespace, Name: env.Name}, stored); err != nil {
		t.Fatalf("get VM: %v", err)
	}
	if vmStoredRunning(stored) {
		t.Fatal("conflict during the restart stop half left the VM marked running")
	}
	if got := stored.GetAnnotations()[vmStopRequestedAnnotation]; got != now.UTC().Format(time.RFC3339) {
		t.Fatalf("stop clock = %q, want %q", got, now.UTC().Format(time.RFC3339))
	}
}

func TestVMProbeFailureWithMissingRecordRecoversStoppedVM(t *testing.T) {
	scheme := vmPortsTestScheme(t)
	image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
	probeErr := errors.New("the HTTPRoute probe could not be read")
	newReader := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
				opts ...client.GetOption,
			) error {
				if _, ok := obj.(*gatewayv1.HTTPRoute); ok {
					return probeErr
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	}
	stopping := vmTestEnvironment()
	stopping.Spec.Running = false
	stopping.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}}
	stopping.Status.Endpoints = []aiv1alpha1.Endpoint{{
		Name: vmTestPortWeb, Address: "10.66.3.100:20000", ListenerPort: 20000,
	}}
	vmi := newVMIObject()
	vmi.SetName(stopping.Name)
	vmi.SetNamespace(stopping.Namespace)
	vmi.SetLabels(vmLabels(stopping.Name))
	vmi.SetUID(types.UID("vm-probe-recovery-vmi"))
	ownVMI(vmi)
	reader := newReader(vmi)
	r := &VMEnvironmentReconciler{Client: reader, APIReader: reader, Scheme: scheme}
	cfg := VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	desired := stopping.DeepCopy()
	handled, err := r.vmSpecGate(context.Background(), stopping, desired, image, nil, nil, vmi, nil, nil, cfg, now)
	if !errors.Is(err, probeErr) || handled {
		t.Fatalf("stop with failed probe: handled=%v err=%v, want retryable probe error", handled, err)
	}
	if len(desired.Status.Endpoints) != 0 {
		t.Fatalf("stop kept endpoints: %v", desired.Status.Endpoints)
	}
	stored := newVirtualMachineObject()
	if err := reader.Get(context.Background(), client.ObjectKey{Namespace: stopping.Namespace, Name: stopping.Name}, stored); err != nil {
		t.Fatalf("stopped record was not recovered: %v", err)
	}
	if vmStoredRunning(stored) {
		t.Fatal("recovered record must be stopped")
	}
	if got := stored.GetAnnotations()[vmStopRequestedAnnotation]; got == now.Format(time.RFC3339) {
		t.Fatalf("recovered stop clock = %q, stamped from the pass start instead of the record write", got)
	}
	clock, err := time.Parse(time.RFC3339, stored.GetAnnotations()[vmStopRequestedAnnotation])
	if err != nil {
		t.Fatalf("recovered stop clock is not RFC3339: %v", err)
	}
	if clock.Before(time.Now().UTC().Add(-time.Minute)) || clock.After(time.Now().UTC()) {
		t.Fatalf("recovered stop clock = %s, want the time of the record write", clock)
	}
	if err := reader.Get(context.Background(), client.ObjectKeyFromObject(vmi), newVMIObject()); err != nil {
		t.Fatalf("instance removed before the graceful window: %v", err)
	}

	later := clock.Add(testVMStopGrace + time.Second)
	desired = stopping.DeepCopy()
	handled, err = r.vmSpecGate(context.Background(), stopping, desired, image, stored, nil, vmi, nil, nil, cfg, later)
	if !errors.Is(err, probeErr) || handled {
		t.Fatalf("later stop pass: handled=%v err=%v, want retryable probe error", handled, err)
	}
	if err := reader.Get(context.Background(), client.ObjectKeyFromObject(vmi), newVMIObject()); !apierrors.IsNotFound(err) {
		t.Fatalf("deadline was not enforced on the recovered record: err=%v", err)
	}

	starting := vmTestEnvironment()
	starting.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}}
	startingVMI := newVMIObject()
	startingVMI.SetName(starting.Name)
	startingVMI.SetNamespace(starting.Namespace)
	startingVMI.SetLabels(vmLabels(starting.Name))
	startingVMI.SetUID(types.UID("vm-probe-recovery-starting-vmi"))
	ownVMI(startingVMI)
	startReader := newReader(startingVMI)
	startR := &VMEnvironmentReconciler{Client: startReader, APIReader: startReader, Scheme: scheme}
	startDesired := starting.DeepCopy()
	handled, err = startR.vmSpecGate(context.Background(), starting, startDesired, image, nil, nil, startingVMI, nil, nil, cfg, now)
	if !errors.Is(err, probeErr) || handled {
		t.Fatalf("start with failed probe: handled=%v err=%v, want retryable probe error", handled, err)
	}
	if err := startReader.Get(context.Background(), client.ObjectKey{Namespace: starting.Namespace, Name: starting.Name}, newVirtualMachineObject()); !apierrors.IsNotFound(err) {
		t.Fatalf("start wrote a VM record despite the probe failure: err=%v", err)
	}
}

func TestVMProbeFailureWithDiskChangeRecoversStoppedVM(t *testing.T) {
	scheme := vmPortsTestScheme(t)
	image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
	probeErr := errors.New("the HTTPRoute probe could not be read")
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}}
	ran := []vmDataDiskAttachment{{
		Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
		VolumeMode: corev1.PersistentVolumeBlock,
	}}
	vmi := virtualMachineInstanceFor(env)
	templateSpec, _, _ := unstructured.NestedMap(newVirtualMachineForGuest(env, true, ran, nil, nil, nil, false).Object,
		specField, "template", specField)
	if err := unstructured.SetNestedMap(vmi.Object, templateSpec, specField); err != nil {
		t.Fatalf("set instance template: %v", err)
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vmi).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption,
		) error {
			if _, ok := obj.(*gatewayv1.HTTPRoute); ok {
				return probeErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	r := &VMEnvironmentReconciler{Client: reader, APIReader: reader, Scheme: scheme}
	cfg := VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}
	desired := env.DeepCopy()

	handled, err := r.vmSpecGate(context.Background(), env, desired, image, nil, nil, vmi, nil, nil, cfg, time.Now())
	if !errors.Is(err, probeErr) || handled {
		t.Fatalf("start with failed probe and changed disks: handled=%v err=%v, want retryable probe error", handled, err)
	}
	stored := newVirtualMachineObject()
	if err := reader.Get(context.Background(), client.ObjectKey{Namespace: env.Namespace, Name: env.Name}, stored); err != nil {
		t.Fatalf("stopped record was not recovered on the probe-error path: %v", err)
	}
	if vmStoredRunning(stored) {
		t.Fatal("recovered record must be stopped")
	}
	if got := stored.GetAnnotations()[vmInstanceDataDiskSignatureAnnotation]; got != vmInstanceDataDiskSignature(vmi) {
		t.Fatalf("recovered record disk signature = %q, want the instance's %q", got, vmInstanceDataDiskSignature(vmi))
	}
	if stored.GetAnnotations()[vmStopRequestedAnnotation] == "" {
		t.Fatal("recovered record has no stop clock")
	}
	if err := reader.Get(context.Background(), client.ObjectKeyFromObject(vmi), newVMIObject()); err != nil {
		t.Fatalf("instance removed before its graceful window: %v", err)
	}
}

func TestVMConflictRecoversMissingRecordOnRestartStop(t *testing.T) {
	scheme := vmPortsTestScheme(t)
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}}
	requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	env.Annotations = map[string]string{vmRestartRequestedAnnotation: requested.Format(time.RFC3339)}
	vmi := virtualMachineInstanceFor(env)
	vmi.SetUID(types.UID("vm-conflict-recovery-vmi"))
	foreign := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
		Name: vmHTTPRouteName(env), Namespace: env.Namespace,
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vmi, foreign).Build()
	r := &VMEnvironmentReconciler{Client: c, APIReader: c, Scheme: scheme}
	image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
	cfg := VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}
	desired := env.DeepCopy()

	handled, err := r.vmSpecGate(context.Background(), env, desired, image, nil, nil, vmi, nil, nil, cfg, time.Now())
	if err != nil || !handled {
		t.Fatalf("vmSpecGate: handled=%v err=%v, want the conflict to stop the pass", handled, err)
	}
	accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
	if accepted == nil || accepted.Status != metav1.ConditionFalse || accepted.Reason != vmReasonNameConflict {
		t.Fatalf("Accepted = %+v, want False/%s", accepted, vmReasonNameConflict)
	}
	stored := newVirtualMachineObject()
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: env.Namespace, Name: env.Name}, stored); err != nil {
		t.Fatalf("stopped record was not recovered on the conflict path: %v", err)
	}
	if vmStoredRunning(stored) {
		t.Fatal("recovered record must be stopped")
	}
	if stored.GetAnnotations()[vmStopRequestedAnnotation] == "" {
		t.Fatal("recovered record has no stop clock")
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(vmi), newVMIObject()); err != nil {
		t.Fatalf("instance removed before its graceful window: %v", err)
	}

	// Once the grace has elapsed, the conflict pass still enforces the stop on
	// the recovered record.
	desired = env.DeepCopy()
	handled, err = r.vmSpecGate(context.Background(), env, desired, image, stored, nil, vmi, nil, nil, cfg,
		time.Now().Add(testVMStopGrace+time.Second))
	if err != nil || !handled {
		t.Fatalf("later conflict pass: handled=%v err=%v, want the conflict to stop the pass", handled, err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(vmi), newVMIObject()); !apierrors.IsNotFound(err) {
		t.Fatalf("deadline was not enforced on the recovered record: err=%v", err)
	}
}

func TestVMPortFindingRecoversMissingRecordOnRestartStop(t *testing.T) {
	scheme := vmPortsTestScheme(t)
	env := vmTestEnvironment()
	env.Spec.Ports = []aiv1alpha1.PortSpec{{Name: vmTestInvalidPortName, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}}
	requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	env.Annotations = map[string]string{vmRestartRequestedAnnotation: requested.Format(time.RFC3339)}
	vmi := virtualMachineInstanceFor(env)
	vmi.SetUID(types.UID("vm-finding-recovery-vmi"))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vmi).Build()
	r := &VMEnvironmentReconciler{Client: c, APIReader: c, Scheme: scheme}
	image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
	cfg := VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}
	desired := env.DeepCopy()

	handled, err := r.vmSpecGate(context.Background(), env, desired, image, nil, nil, vmi, nil, nil, cfg, time.Now())
	if err != nil || !handled {
		t.Fatalf("vmSpecGate: handled=%v err=%v, want the finding to stop the pass", handled, err)
	}
	accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
	if accepted == nil || accepted.Status != metav1.ConditionFalse || accepted.Reason != reasonPortNameInvalid {
		t.Fatalf("Accepted = %+v, want False/%s", accepted, reasonPortNameInvalid)
	}
	stored := newVirtualMachineObject()
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: env.Namespace, Name: env.Name}, stored); err != nil {
		t.Fatalf("stopped record was not recovered on the finding path: %v", err)
	}
	if vmStoredRunning(stored) {
		t.Fatal("recovered record must be stopped")
	}
	if stored.GetAnnotations()[vmStopRequestedAnnotation] == "" {
		t.Fatal("recovered record has no stop clock")
	}
}

func TestVMStepFailureWithdrawsEndpointsAndRouteStatus(t *testing.T) {
	desired := vmTestEnvironment()
	desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhaseRunning}
	desired.Status.Endpoints = []aiv1alpha1.Endpoint{{
		Name: sshPortName, Address: vmTestSSHEndpoint, ListenerPort: 20000,
	}}
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, true, reasonPublished, "published")
	stepErr := errors.New("step failed")
	r := &VMEnvironmentReconciler{}
	result, err := r.recordVMStepFailure(desired, stepErr)
	if !errors.Is(err, stepErr) || result.RequeueAfter != 0 {
		t.Fatalf("recordVMStepFailure: result=%+v err=%v, want the step error", result, err)
	}
	if desired.Status.Phase == nil || desired.Status.Phase.Name != aiv1alpha1.VMPhaseFailed ||
		desired.Status.Phase.Reason != reasonReconcileFailed {
		t.Fatalf("phase = %+v, want Failed/%s", desired.Status.Phase, reasonReconcileFailed)
	}
	if len(desired.Status.Endpoints) != 0 {
		t.Fatalf("step failure kept endpoints: %v", desired.Status.Endpoints)
	}
	route := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionRouteReady)
	if route == nil || route.Status != metav1.ConditionFalse || route.Reason != reasonReconcileFailed ||
		!strings.Contains(route.Message, stepErr.Error()) {
		t.Fatalf("RouteReady = %+v, want False/%s with the step error", route, reasonReconcileFailed)
	}
}
