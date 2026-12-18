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
	"fmt"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// stampVMAccessRoutes stands in for the gateway controller, which envtest does
// not run: it admits the environment's ListenerSet and writes status.parents on
// every route published under its labels. Call it from inside the Eventually
// that asserts on the routes' effect.
func stampVMAccessRoutes(g Gomega, env *aiv1alpha1.VMEnvironment) {
	stampListenerSet(g, vmListenerSetName(env), true, "", "")
	label := client.MatchingLabels{vmEnvironmentLabelKey: env.Name}

	tcpRoutes := &gatewayv1.TCPRouteList{}
	g.Expect(k8sClient.List(ctx, tcpRoutes, client.InNamespace(testNamespace), label)).To(Succeed())
	for i := range tcpRoutes.Items {
		route := &tcpRoutes.Items[i]
		wanted := gatewayRouteParents(route.Spec.ParentRefs[0], route.Generation, true, "", "")
		if apiequality.Semantic.DeepEqual(route.Status.Parents, wanted) {
			continue
		}
		route.Status.Parents = wanted
		g.Expect(k8sClient.Status().Update(ctx, route)).To(Succeed())
	}

	udpRoutes := &gatewayv1.UDPRouteList{}
	g.Expect(k8sClient.List(ctx, udpRoutes, client.InNamespace(testNamespace), label)).To(Succeed())
	for i := range udpRoutes.Items {
		route := &udpRoutes.Items[i]
		wanted := gatewayRouteParents(route.Spec.ParentRefs[0], route.Generation, true, "", "")
		if apiequality.Semantic.DeepEqual(route.Status.Parents, wanted) {
			continue
		}
		route.Status.Parents = wanted
		g.Expect(k8sClient.Status().Update(ctx, route)).To(Succeed())
	}

	httpRoutes := &gatewayv1.HTTPRouteList{}
	g.Expect(k8sClient.List(ctx, httpRoutes, client.InNamespace(testNamespace), label)).To(Succeed())
	for i := range httpRoutes.Items {
		route := &httpRoutes.Items[i]
		wanted := gatewayRouteParents(route.Spec.ParentRefs[0], route.Generation, true, "", "")
		if apiequality.Semantic.DeepEqual(route.Status.Parents, wanted) {
			continue
		}
		route.Status.Parents = wanted
		g.Expect(k8sClient.Status().Update(ctx, route)).To(Succeed())
	}
}

func vmEndpointByName(endpoints []aiv1alpha1.Endpoint, name string) *aiv1alpha1.Endpoint {
	for i := range endpoints {
		if endpoints[i].Name == name {
			return &endpoints[i]
		}
	}
	return nil
}

func vmRivalListenerSet(name string, ports []int32) *gatewayv1.ListenerSet {
	listeners := make([]gatewayv1.ListenerEntry, 0, len(ports))
	for _, port := range ports {
		listeners = append(listeners, gatewayv1.ListenerEntry{
			Name:     gatewayv1.SectionName(fmt.Sprintf("rival-%d", port)),
			Protocol: gatewayv1.TCPProtocolType,
			Port:     port,
		})
	}
	return &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{
				Group:     ptr(gatewayv1.Group(gatewayAPIGroup)),
				Kind:      ptr(gatewayv1.Kind(gatewayKind)),
				Namespace: ptr(gatewayv1.Namespace(testNamespace)),
				Name:      gatewayv1.ObjectName(vmTestGatewayName),
			},
			Listeners: listeners,
		},
	}
}

var _ = Describe("VMEnvironment application ports", func() {
	It("publishes HTTP, TCP and UDP endpoints, withdraws them on stop and restores the same ports on start", func() {
		createConsoleTestGateway()
		ensureLoopImage()
		name := vmLoopEnvName + "-ports"
		spec := vmLoopEnvSpec(true, nil)
		spec.Ports = []aiv1alpha1.PortSpec{
			{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
			{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
			{Name: vmTestPortDNS, Type: aiv1alpha1.PortTypeUDP, ContainerPort: 53},
		}
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec:       spec,
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)
		waitForVMState(name, true)
		createVMLoopInstance(name)

		ports := map[string]int32{}
		Eventually(func(g Gomega) {
			stampVMAccessRoutes(g, env)
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseRunning),
				"phase reason %s: %s; conditions: %+v", got.Status.Phase.Reason, got.Status.Phase.Message, got.Status.Conditions)
			g.Expect(got.Status.Endpoints).To(HaveLen(6))

			ssh := got.Status.Endpoints[0]
			g.Expect(ssh.Name).To(Equal(sshPortName))
			g.Expect(strings.HasPrefix(ssh.Address, "ssh://"+vmGuestUser+"@"+testGatewayIP+":")).To(BeTrue())
			g.Expect(ssh.ListenerPort).To(BeNumerically(">=", testL4PortRangeStart))
			consoleBase := testGatewayIP + ":80/dev/" + testNamespace + "/" + name + "/console"
			g.Expect(got.Status.Endpoints[1]).To(Equal(aiv1alpha1.Endpoint{
				Name: "vnc", Address: "vnc://" + consoleBase + "/vnc",
			}))
			g.Expect(got.Status.Endpoints[2]).To(Equal(aiv1alpha1.Endpoint{
				Name: "serial", Address: "serial://" + consoleBase + "/serial",
			}))
			g.Expect(got.Status.Endpoints[3]).To(Equal(aiv1alpha1.Endpoint{
				Name:         vmTestPortWeb,
				Address:      "http://" + testGatewayIP + ":80/dev/" + testNamespace + "/" + name + "/port/web/",
				ListenerPort: 80,
			}))

			postgres := got.Status.Endpoints[4]
			g.Expect(postgres.Name).To(Equal(vmTestPortPostgres))
			g.Expect(postgres.ListenerPort).To(BeNumerically(">=", testL4PortRangeStart))
			g.Expect(postgres.ListenerPort).To(BeNumerically("<=", 20100))
			g.Expect(postgres.Address).To(Equal(testGatewayIP + ":" + strconv.Itoa(int(postgres.ListenerPort))))

			dns := got.Status.Endpoints[5]
			g.Expect(dns.Name).To(Equal(vmTestPortDNS))
			g.Expect(dns.ListenerPort).To(BeNumerically(">=", testL4PortRangeStart))
			g.Expect(dns.ListenerPort).To(BeNumerically("<=", 20100))
			g.Expect(dns.Address).To(Equal(testGatewayIP + ":" + strconv.Itoa(int(dns.ListenerPort))))

			ports = map[string]int32{
				sshPortName:        ssh.ListenerPort,
				vmTestPortPostgres: postgres.ListenerPort,
				vmTestPortDNS:      dns.ListenerPort,
			}
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		// The ListenerSet declares one listener per endpoint, on the allocated
		// port and transport.
		set := &gatewayv1.ListenerSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: vmListenerSetName(env)}, set)).To(Succeed())
		Expect(set.Spec.Listeners).To(HaveLen(3))
		wantProtocols := map[string]gatewayv1.ProtocolType{
			sshPortName:        gatewayv1.TCPProtocolType,
			vmTestPortPostgres: gatewayv1.TCPProtocolType,
			vmTestPortDNS:      gatewayv1.UDPProtocolType,
		}
		for _, listener := range set.Spec.Listeners {
			endpoint := l4ListenerEndpoint(listener.Name)
			Expect(listener.Port).To(Equal(ports[endpoint]), "listener %s", listener.Name)
			Expect(listener.Protocol).To(Equal(wantProtocols[endpoint]), "listener %s", listener.Name)
		}

		// Each L4 route targets the guest Service on the declared guest port.
		tcpRoutes := &gatewayv1.TCPRouteList{}
		Expect(k8sClient.List(ctx, tcpRoutes, client.InNamespace(testNamespace),
			client.MatchingLabels{vmEnvironmentLabelKey: name})).To(Succeed())
		Expect(tcpRoutes.Items).To(HaveLen(2))
		postgresRoute := &gatewayv1.TCPRoute{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Namespace: testNamespace, Name: vmTCPRouteName(env, ports[vmTestPortPostgres]),
		}, postgresRoute)).To(Succeed())
		postgresBackend := postgresRoute.Spec.Rules[0].BackendRefs[0]
		Expect(string(postgresBackend.Name)).To(Equal(vmSSHServiceName(env)))
		Expect(*postgresBackend.Port).To(Equal(gatewayv1.PortNumber(5432)))
		Expect(string(*postgresRoute.Spec.ParentRefs[0].SectionName)).To(Equal(
			l4ListenerName(vmTestPortPostgres, gatewayv1.TCPProtocolType, ports[vmTestPortPostgres])))

		udpRoutes := &gatewayv1.UDPRouteList{}
		Expect(k8sClient.List(ctx, udpRoutes, client.InNamespace(testNamespace),
			client.MatchingLabels{vmEnvironmentLabelKey: name})).To(Succeed())
		Expect(udpRoutes.Items).To(HaveLen(1))
		udpRoute := &udpRoutes.Items[0]
		Expect(udpRoute.Name).To(Equal(vmUDPRouteName(env, ports[vmTestPortDNS])))
		dnsBackend := udpRoute.Spec.Rules[0].BackendRefs[0]
		Expect(string(dnsBackend.Name)).To(Equal(vmSSHServiceName(env)))
		Expect(*dnsBackend.Port).To(Equal(gatewayv1.PortNumber(53)))

		appRoute := &gatewayv1.HTTPRoute{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: vmHTTPRouteName(env)}, appRoute)).To(Succeed())
		Expect(appRoute.Spec.Rules).To(HaveLen(1))
		Expect(*appRoute.Spec.Rules[0].Matches[0].Path.Value).To(Equal(
			"/dev/" + testNamespace + "/" + name + "/port/web/"))
		webBackend := appRoute.Spec.Rules[0].BackendRefs[0].BackendRef
		Expect(string(webBackend.Name)).To(Equal(vmSSHServiceName(env)))
		Expect(*webBackend.Port).To(Equal(gatewayv1.PortNumber(8080)))

		// The guest Service exposes every application port on its guest port.
		service := &corev1.Service{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: vmSSHServiceName(env)}, service)).To(Succeed())
		servicePorts := map[string]corev1.ServicePort{}
		for _, sp := range service.Spec.Ports {
			servicePorts[sp.Name] = sp
		}
		Expect(servicePorts[vmTestPortWeb].Port).To(Equal(int32(8080)))
		Expect(servicePorts[vmTestPortPostgres].Port).To(Equal(int32(5432)))
		Expect(servicePorts[vmTestPortPostgres].Protocol).To(Equal(corev1.ProtocolTCP))
		Expect(servicePorts[vmTestPortDNS].Port).To(Equal(int32(53)))
		Expect(servicePorts[vmTestPortDNS].Protocol).To(Equal(corev1.ProtocolUDP))

		// Stopping withholds every endpoint while the ListenerSet keeps the
		// ports reserved.
		requestStop(env)
		waitForVMState(name, false)
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseStopped))
			g.Expect(got.Status.Endpoints).To(BeEmpty())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: vmListenerSetName(env)}, set)).To(Succeed())

		// Simulate KubeVirt removing the old instance after the VM was asked to
		// stop, and wait until it is gone before requesting the start.
		Eventually(func(g Gomega) {
			vmi := newVMIObject()
			vmi.SetName(name)
			vmi.SetNamespace(testNamespace)
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(vmi), vmi)
			if apierrors.IsNotFound(err) {
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(k8sClient.Delete(ctx, vmi, client.GracePeriodSeconds(0))).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Eventually(func(g Gomega) {
			vmi := newVMIObject()
			vmi.SetName(name)
			vmi.SetNamespace(testNamespace)
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(vmi), vmi)
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		// Starting again restores the same listener ports on a fresh instance.
		Eventually(func(g Gomega) {
			latest := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), latest)).To(Succeed())
			latest.Spec.Running = true
			g.Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		waitForVMState(name, true)
		createVMLoopInstance(name)
		Eventually(func(g Gomega) {
			stampVMAccessRoutes(g, env)
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseRunning))
			g.Expect(got.Status.Endpoints).To(HaveLen(6))
			for endpointName, port := range ports {
				ep := vmEndpointByName(got.Status.Endpoints, endpointName)
				g.Expect(ep).NotTo(BeNil(), endpointName)
				g.Expect(ep.ListenerPort).To(Equal(port), endpointName)
			}
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	DescribeTable("refuses an invalid spec.ports before scheduling anything",
		func(suffix string, ports []aiv1alpha1.PortSpec, wantReason, wantMessage string) {
			ensureLoopImage()
			name := vmLoopEnvName + "-port-refused-" + suffix
			spec := vmLoopEnvSpec(true, nil)
			spec.Ports = ports
			env := &aiv1alpha1.VMEnvironment{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
				Spec:       spec,
			}
			Expect(k8sClient.Create(ctx, env)).To(Succeed())
			DeferCleanup(func() {
				deleteVMEnvironment(name)
			})

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.VMEnvironment{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
				accepted := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionAccepted)
				g.Expect(accepted).NotTo(BeNil())
				g.Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(accepted.Reason).To(Equal(wantReason))
				g.Expect(accepted.Message).To(ContainSubstring(wantMessage))
				g.Expect(got.Status.Phase).NotTo(BeNil())
				g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
				g.Expect(got.Status.Endpoints).To(BeEmpty())
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			// The pass stopped at the gate: no guest was ever rendered.
			Consistently(func(g Gomega) {
				vm := newVirtualMachineObject()
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, vm)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
				vmi := newVMIObject()
				vmi.SetName(name)
				vmi.SetNamespace(testNamespace)
				err = k8sClient.Get(ctx, client.ObjectKeyFromObject(vmi), vmi)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}, time.Second, 200*time.Millisecond).Should(Succeed())
		},
		Entry("a name reserved by the platform", "reserved",
			[]aiv1alpha1.PortSpec{{Name: sshPortName, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 2222}},
			reasonPortCollision, "reserved by the platform"),
		Entry("TCP and UDP on one guest port", "protocol-clash",
			[]aiv1alpha1.PortSpec{
				{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
				{Name: "postgres-udp", Type: aiv1alpha1.PortTypeUDP, ContainerPort: 5432},
			},
			reasonPortCollision, "guest port 5432"),
		Entry("a name that is not a valid Service port name", "bad-name",
			[]aiv1alpha1.PortSpec{{Name: vmTestInvalidPortName, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080}},
			reasonPortNameInvalid, vmTestInvalidPortMessage),
		Entry("a TCP application port on the guest SSH port", "ssh-port",
			[]aiv1alpha1.PortSpec{{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: vmSSHPort}},
			reasonPortCollision, "guest port 22"),
	)

	It("rejects a duplicate port name at admission", func() {
		name := vmLoopEnvName + "-port-refused-duplicate"
		spec := vmLoopEnvSpec(true, nil)
		spec.Ports = []aiv1alpha1.PortSpec{
			{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
			{Name: vmTestPortWeb, Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8081},
		}
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec:       spec,
		}
		err := k8sClient.Create(ctx, env)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("Duplicate value"))
	})

	It("refuses an environment when the L4 port pool is exhausted", func() {
		createConsoleTestGateway()
		ensureLoopImage()

		// Every port of the suite's 20000-20100 range is held by peers. Each
		// ListenerSet carries at most 64 listeners, so two cover the range.
		var filled []int32
		for p := int32(testL4PortRangeStart); p <= 20100; p++ {
			filled = append(filled, p)
		}
		rivalA := vmRivalListenerSet("rival-fill-a", filled[:64])
		rivalB := vmRivalListenerSet("rival-fill-b", filled[64:])
		Expect(k8sClient.Create(ctx, rivalA)).To(Succeed())
		Expect(k8sClient.Create(ctx, rivalB)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, rivalA)
			_ = k8sClient.Delete(ctx, rivalB)
		})

		name := vmLoopEnvName + "-port-exhausted"
		spec := vmLoopEnvSpec(true, nil)
		spec.Ports = []aiv1alpha1.PortSpec{
			{Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432},
		}
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec:       spec,
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			accepted := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionAccepted)
			g.Expect(accepted).NotTo(BeNil())
			g.Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(accepted.Reason).To(Equal(reasonPortPoolExhausted))
			g.Expect(accepted.Message).To(ContainSubstring("only 0 free"))
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
			g.Expect(got.Status.Endpoints).To(BeEmpty())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Consistently(func(g Gomega) {
			vm := newVirtualMachineObject()
			err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, vm)
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			vmi := newVMIObject()
			vmi.SetName(name)
			vmi.SetNamespace(testNamespace)
			err = k8sClient.Get(ctx, client.ObjectKeyFromObject(vmi), vmi)
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}, time.Second, 200*time.Millisecond).Should(Succeed())
	})
})
