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
	"net"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// vmTestUnderlayPool is the pool the underlay specs claim from, and the gateway
// is what §9.3 asks the status to name once the address is assigned.
const (
	vmTestUnderlayPool    = "vm-test-pool"
	vmTestUnderlayAddress = "10.66.3.5"
	vmTestUnderlayGateway = "10.66.3.1"
)

// vmNetplanRoute is one route of a netplan entry, as the specs read it back:
// the destination and the gateway it is laid via.
type vmNetplanRoute struct {
	To  string `yaml:"to"`
	Via string `yaml:"via"`
}

// underlayEnvironment is the minimal environment asking for an underlay address.
func underlayEnvironment() *aiv1alpha1.VMEnvironment {
	env := vmTestEnvironment()
	env.Spec.Network = &aiv1alpha1.VMNetworkSpec{Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: vmTestUnderlayPool}}
	return env
}

// underlayReconciler is the in-memory reconciler with the IPAM kinds served,
// which is what makes the underlay step reach the claim rather than report the
// kind missing.
func underlayReconciler(objs ...client.Object) (*VMEnvironmentReconciler, client.Client, chan string) {
	r, c, emitted := newLifecycleReconciler(objs...)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPClaim"), meta.RESTScopeNamespace)
	mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPPool"), meta.RESTScopeRoot)
	r.RESTMapper = mapper
	return r, c, emitted
}

// underlayClaim is the claim the controller creates, as IPAM would leave it: the
// environment's own, bound to the pool the spec names.
func underlayClaim(env *aiv1alpha1.VMEnvironment, pool string) *ipamv1alpha1.IPClaim {
	claim := &ipamv1alpha1.IPClaim{
		ObjectMeta: metav1.ObjectMeta{Name: vmIPClaimName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name)},
		Spec:       ipamv1alpha1.IPClaimSpec{PoolRef: pool, NAD: vmUnderlayNADName(env)},
	}
	ownedBy(claim, env)
	claim.Status.AssignedIP = vmTestUnderlayAddress
	return claim
}

// setUnderlayClaimReady records the verdict IPAM writes on the claim.
func setUnderlayClaimReady(claim *ipamv1alpha1.IPClaim, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&claim.Status.Conditions, metav1.Condition{
		Type: ipamv1alpha1.ConditionReady, Status: status, Reason: reason, Message: message,
	})
}

// underlayTestPool is the pool the address came from, as IPAM stores it.
func underlayTestPool(pool string) *ipamv1alpha1.IPPool {
	return &ipamv1alpha1.IPPool{
		ObjectMeta: metav1.ObjectMeta{Name: pool},
		Spec: ipamv1alpha1.IPPoolSpec{
			NADTemplate: &ipamv1alpha1.NADTemplate{Gateway: vmTestUnderlayGateway},
		},
	}
}

var _ = Describe("VMEnvironment underlay", func() {
	It("creates the claim and waits for IPAM to assign an address", func() {
		env := underlayEnvironment()
		r, c, emitted := underlayReconciler(env)

		state, err := r.reconcileUnderlay(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.requested).To(BeTrue())
		Expect(state.ready).To(BeFalse())
		Expect(state.address).To(BeEmpty())
		// The pass that creates it has no verdict to read, and a guess is not one.
		Expect(state.reason).To(Equal(reasonPlatformNotReady))
		Expect(state.message).To(ContainSubstring(vmTestUnderlayPool))

		claim := &ipamv1alpha1.IPClaim{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: vmIPClaimName(env)}, claim)).To(Succeed())
		Expect(claim.Spec.PoolRef).To(Equal(vmTestUnderlayPool))
		Expect(claim.Spec.NAD).To(Equal(vmUnderlayNADName(env)))
		Expect(claim.Labels).To(HaveKeyWithValue(vmEnvironmentLabelKey, env.Name))
		// The owner reference is what the deletion path and the watch key on.
		Expect(vmOwnedBy(claim, env)).To(BeTrue())
		Consistently(emitted).ShouldNot(Receive())
	})

	It("reports the assigned address and names the pool's gateway", func() {
		env := underlayEnvironment()
		claim := underlayClaim(env, vmTestUnderlayPool)
		setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
		r, _, _ := underlayReconciler(env, claim, underlayTestPool(vmTestUnderlayPool))

		state, err := r.reconcileUnderlay(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.requested).To(BeTrue())
		Expect(state.ready).To(BeTrue())
		Expect(state.address).To(Equal(vmTestUnderlayAddress))
		Expect(state.reason).To(Equal(reasonReady))
		// Two interfaces can mean two default routes; the pool is what decides
		// which one is effective, and §9.3 puts that fact in the status message.
		Expect(state.message).To(ContainSubstring(vmTestUnderlayGateway))
		Expect(state.message).To(ContainSubstring(vmTestUnderlayPool))
	})

	It("waits while an address is held and its network is not minted yet", func() {
		env := underlayEnvironment()
		claim := underlayClaim(env, vmTestUnderlayPool)
		setUnderlayClaimReady(claim, metav1.ConditionFalse, ipamv1alpha1.ReasonReserved,
			"address "+vmTestUnderlayAddress+" reserved from pool "+vmTestUnderlayPool+"; its NAD is not ready yet")
		claim.Status.Blockers = []ipamv1alpha1.Blocker{
			{Kind: "NetworkAttachmentDefinition", Namespace: env.Namespace, Name: vmUnderlayNADName(env)},
		}
		r, _, _ := underlayReconciler(env, claim)

		state, err := r.reconcileUnderlay(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.ready).To(BeFalse())
		// Holding an address is progress, not a failure: no user action shortens it.
		Expect(state.reason).To(Equal(reasonPlatformNotReady))
		// The address is reported all the same: IPAM keeps it across a NAD it has
		// to mint again, and status.ip mirrors what the claim holds. Only ready
		// gates the render.
		Expect(state.address).To(Equal(vmTestUnderlayAddress))
		Expect(state.message).To(ContainSubstring(ipamv1alpha1.ReasonReserved))
		Expect(state.message).To(ContainSubstring(vmTestUnderlayAddress))
		// The blocker is named, because the reader's next step is to look at it.
		Expect(state.message).To(ContainSubstring("NetworkAttachmentDefinition " + vmUnderlayNADName(env)))
	})

	It("maps IPAM's failures onto the environment's vocabulary", func() {
		mapped := map[string]string{
			ipamv1alpha1.ReasonPoolNotFound:       vmReasonIPPoolNotReady,
			ipamv1alpha1.ReasonRangeInvalid:       vmReasonIPPoolNotReady,
			ipamv1alpha1.ReasonRangeFullyExcluded: vmReasonIPPoolNotReady,
			ipamv1alpha1.ReasonRangeExhausted:     vmReasonIPPoolExhausted,

			ipamv1alpha1.ReasonNamespaceNotAllowed: vmReasonUnderlayUnavailable,
			ipamv1alpha1.ReasonTemplateMissing:     vmReasonUnderlayUnavailable,
			ipamv1alpha1.ReasonNADNotOwned:         vmReasonUnderlayUnavailable,
			ipamv1alpha1.ReasonMultusMissing:       vmReasonUnderlayUnavailable,
			ipamv1alpha1.ReasonAddressUnavailable:  vmReasonUnderlayUnavailable,
			ipamv1alpha1.ReasonAddressOutOfRange:   vmReasonUnderlayUnavailable,
			ipamv1alpha1.ReasonAddressExcluded:     vmReasonUnderlayUnavailable,
			ipamv1alpha1.ReasonExactNotAllowed:     vmReasonUnderlayUnavailable,
			ipamv1alpha1.ReasonAllocationInvalid:   vmReasonUnderlayUnavailable,
		}
		for reason, want := range mapped {
			got, ok := vmUnderlayFailureReason(reason)
			Expect(ok).To(BeTrue(), reason)
			Expect(got).To(Equal(want), reason)
		}
		// Nothing else is a failure the environment reports: an unmapped reason
		// keeps the pass Pending with IPAM's own sentence in the message, which is
		// what Reserved and any future progress reason needs.
		for _, reason := range []string{ipamv1alpha1.ReasonReserved, ipamv1alpha1.ReasonBound, "NotAVerdictYet"} {
			_, ok := vmUnderlayFailureReason(reason)
			Expect(ok).To(BeFalse(), reason)
		}
	})

	It("relays an address conflict without failing the environment", func() {
		env := underlayEnvironment()
		claim := underlayClaim(env, vmTestUnderlayPool)
		setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
		meta.SetStatusCondition(&claim.Status.Conditions, metav1.Condition{
			Type: ipamv1alpha1.ConditionDuplicateAddress, Status: metav1.ConditionTrue,
			Reason: ipamv1alpha1.ReasonDuplicateAddress, Message: "10.66.3.5 answers from a MAC the platform does not allocate",
		})
		r, c, emitted := underlayReconciler(env, claim, underlayTestPool(vmTestUnderlayPool))

		state, err := r.reconcileUnderlay(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		// The address is the environment's and works; the phase is not changed here
		// and no condition of its own is added (§12.2).
		Expect(state.ready).To(BeTrue())
		Expect(state.message).To(ContainSubstring("duplicate"))
		Expect(state.message).To(ContainSubstring("a MAC the platform does not allocate"))
		Eventually(emitted).Should(Receive(ContainSubstring(ipamv1alpha1.ReasonDuplicateAddress)))

		// Raise it once per finding. The stored status is where the finding is
		// recorded, so the next pass over the same conflict is silent.
		stored := env.DeepCopy()
		setVMCondition(&stored.Status.Conditions, aiv1alpha1.ConditionPlatformReady, true, state.reason, state.message)
		_, err = r.reconcileUnderlay(ctx, stored)
		Expect(err).NotTo(HaveOccurred())
		Consistently(emitted).ShouldNot(Receive())

		// The record outlives a readiness blip. IPAM puts the claim back to
		// Reserved while it mints the NAD the address was carried on, and the
		// not-ready verdict reports the finding too: the stored message is where
		// it lives, so a pass that replaced it with one without the finding would
		// have the warning raised a second time once the address came back.
		setUnderlayClaimReady(claim, metav1.ConditionFalse, ipamv1alpha1.ReasonReserved,
			"the address is held while the network carrying it is minted again")
		Expect(c.Status().Update(ctx, claim)).To(Succeed())
		blip, err := r.reconcileUnderlay(ctx, stored)
		Expect(err).NotTo(HaveOccurred())
		Expect(blip.ready).To(BeFalse())
		Expect(blip.message).To(ContainSubstring("duplicate"))
		setVMCondition(&stored.Status.Conditions, aiv1alpha1.ConditionPlatformReady, false, blip.reason, blip.message)
		Consistently(emitted).ShouldNot(Receive())

		setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
		Expect(c.Status().Update(ctx, claim)).To(Succeed())
		_, err = r.reconcileUnderlay(ctx, stored)
		Expect(err).NotTo(HaveOccurred())
		Consistently(emitted).ShouldNot(Receive())
	})

	It("leaves the environment alone when it asks for no underlay", func() {
		env := vmTestEnvironment()
		r, c, _ := underlayReconciler(env)

		state, err := r.reconcileUnderlay(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.requested).To(BeFalse())
		Expect(state.ready).To(BeFalse())
		Expect(state.address).To(BeEmpty())

		claim := &ipamv1alpha1.IPClaim{}
		err = c.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: vmIPClaimName(env)}, claim)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("refuses to take an address under a name another owner holds", func() {
		env := underlayEnvironment()
		foreign := underlayClaim(env, vmTestUnderlayPool)
		// A claim of the same name that this environment does not control: it is
		// not renamed away from the address it may already carry.
		foreign.OwnerReferences[0].UID = types.UID("another-owner")
		r, _, _ := underlayReconciler(env, foreign)

		state, err := r.reconcileUnderlay(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.ready).To(BeFalse())
		Expect(state.reason).To(Equal(vmReasonUnderlayUnavailable))
		Expect(state.message).To(ContainSubstring("another owner"))
	})

	It("refuses to move a claimed address to another pool", func() {
		env := underlayEnvironment()
		claim := underlayClaim(env, "some-other-pool")
		setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
		r, _, _ := underlayReconciler(env, claim)

		state, err := r.reconcileUnderlay(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.ready).To(BeFalse())
		Expect(state.reason).To(Equal(vmReasonUnderlayUnavailable))
		// A claim is not reusable (§9.2): the message has to say what the fix is.
		Expect(state.message).To(ContainSubstring("some-other-pool"))
		Expect(state.message).To(ContainSubstring(vmTestUnderlayPool))
		Expect(state.message).To(ContainSubstring("new environment"))
	})

	It("refuses a claim that would mint a network other than the one named", func() {
		env := underlayEnvironment()
		claim := underlayClaim(env, vmTestUnderlayPool)
		// spec.nad is immutable only once an address is bound, so an editor can
		// still clear it before then — and a claim without one binds an address and
		// mints no network. Ready=True would then promise a NAD that does not exist.
		claim.Spec.NAD = ""
		setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
		r, _, _ := underlayReconciler(env, claim)

		state, err := r.reconcileUnderlay(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.ready).To(BeFalse())
		Expect(state.reason).To(Equal(vmReasonUnderlayUnavailable))
		Expect(state.message).To(ContainSubstring(vmUnderlayNADName(env)))
		Expect(state.message).To(ContainSubstring("delete the claim"))
	})
})

var _ = Describe("VMEnvironment underlay rendering", func() {
	It("attaches the second interface to the NAD the claim mints", func() {
		env := underlayEnvironment()
		vm := newVirtualMachine(env, true, nil)

		interfaces, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "domain", "devices", "interfaces")
		Expect(interfaces).To(HaveLen(2))
		// The pod network keeps its place: the console, the SSH endpoint and the
		// application ports are published over it (§9.1).
		Expect(interfaces[0]).To(HaveKeyWithValue(nameField, vmPodInterfaceName))
		Expect(interfaces[0]).To(HaveKey("masquerade"))
		Expect(interfaces[0]).To(HaveKeyWithValue("macAddress", vmInterfaceMAC(env, vmPodInterfaceName)))
		Expect(interfaces[1]).To(HaveKeyWithValue(nameField, vmUnderlayInterfaceName))
		Expect(interfaces[1]).To(HaveKey("bridge"))
		Expect(interfaces[1]).To(HaveKeyWithValue("macAddress", vmInterfaceMAC(env, vmUnderlayInterfaceName)))

		networks, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "networks")
		Expect(networks).To(HaveLen(2))
		Expect(networks[0]).To(HaveKey("pod"))
		Expect(networks[1]).To(HaveKeyWithValue(nameField, vmUnderlayInterfaceName))
		multus, _, _ := unstructured.NestedStringMap(networks[1].(map[string]any), "multus")
		// A multus network is namespace-qualified, and the claim mints the NAD in
		// the environment's own namespace.
		Expect(multus).To(Equal(map[string]string{"networkName": env.Namespace + "/" + vmUnderlayNADName(env)}))
		Expect(networks[1]).NotTo(HaveKey("pod"))
	})

	It("pins the pod network's gateway to the one the guest's routes name, and only when there is an underlay", func() {
		// The masquerade binding generates the guest's pod-side interface — its
		// address, its gateway, the answer it is configured with — from the pod
		// network's virtual CIDR, defaulting to a range of KubeVirt's own. The
		// routes the guest carries name the gateway derived from that range
		// (::vmPodClusterRoutes), so the platform states the range instead of
		// assuming the binding's default: a value the netplan names is one this
		// operator has to know, not one it may leave to whoever changes a default.
		podNetworkOf := func(env *aiv1alpha1.VMEnvironment) map[string]any {
			vm := newVirtualMachine(env, true, nil)
			networks, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "networks")
			pod, _, _ := unstructured.NestedMap(networks[0].(map[string]any), "pod")
			return pod
		}

		Expect(podNetworkOf(underlayEnvironment())).To(HaveKeyWithValue("vmNetworkCIDR", vmPodNetworkCIDR))
		// Without an underlay the guest has one default route and no route of its
		// own names the gateway, so the binding's own default stands.
		Expect(podNetworkOf(vmTestEnvironment())).NotTo(HaveKey("vmNetworkCIDR"))
	})

	It("matches each netplan entry by MAC, orders the routes and states DNS on the pod link alone", func() {
		env := underlayEnvironment()
		var parsed struct {
			Ethernets map[string]struct {
				Match struct {
					MACAddress string `yaml:"macaddress"`
				} `yaml:"match"`
				DHCP4       bool `yaml:"dhcp4"`
				Nameservers struct {
					Addresses []string `yaml:"addresses"`
				} `yaml:"nameservers"`
				Routes         []vmNetplanRoute `yaml:"routes"`
				DHCP4Overrides struct {
					// sigs.k8s.io/yaml reads the json tag, and these are the only
					// two keys a Go field name cannot be matched to.
					RouteMetric *int  `json:"route-metric"`
					UseDNS      *bool `json:"use-dns"`
				} `json:"dhcp4-overrides"`
			} `yaml:"ethernets"`
		}
		Expect(yaml.Unmarshal([]byte(vmNetworkData(env, []string{testVMDNSServer},
			[]string{testVMServiceCIDR, testVMPodCIDR})), &parsed)).To(Succeed())
		Expect(parsed.Ethernets).To(HaveLen(2))

		pod := parsed.Ethernets[vmPodInterfaceName]
		underlay := parsed.Ethernets[vmUnderlayInterfaceName]
		Expect(pod.Match.MACAddress).To(Equal(vmInterfaceMAC(env, vmPodInterfaceName)))
		Expect(underlay.Match.MACAddress).To(Equal(vmInterfaceMAC(env, vmUnderlayInterfaceName)))
		// Two definitions that both matched a virtio NIC would leave one of them
		// unconfigured; the MAC is what makes each select exactly one.
		Expect(pod.Match.MACAddress).NotTo(Equal(underlay.Match.MACAddress))
		Expect(pod.DHCP4).To(BeTrue())
		Expect(underlay.DHCP4).To(BeTrue())
		Expect(pod.Nameservers.Addresses).To(ConsistOf(testVMDNSServer))
		Expect(underlay.Nameservers.Addresses).To(BeEmpty())

		// Both answers carry a default route, and the metric is what decides which
		// one the guest's traffic leaves by: the pool's gateway is the effective
		// one (§9.3), so the underlay's route has to be the lower of the two.
		Expect(pod.DHCP4Overrides.RouteMetric).NotTo(BeNil())
		Expect(underlay.DHCP4Overrides.RouteMetric).NotTo(BeNil())
		Expect(*underlay.DHCP4Overrides.RouteMetric).To(BeNumerically("<", *pod.DHCP4Overrides.RouteMetric))

		// The metric cannot fix the reply path, though: the guest's pod-side address
		// is KubeVirt's own private one (::vmPodNetworkCIDR), so every in-cluster
		// client — the console, the SSH endpoint, the published ports — is off-link
		// on that interface, and a reply addressed to it leaves by whatever route
		// wins the default, which is the underlay's, whose fabric forwards node
		// addresses and does not route the cluster's own ranges. The pod interface
		// therefore carries those ranges as routes of its own, laid via the pod
		// gateway, which is what keeps a reply on the path it arrived by (§9.1)
		// while the pool's gateway stays the default (§9.3).
		Expect(pod.Routes).To(ConsistOf(
			vmNetplanRoute{To: testVMServiceCIDR, Via: vmPodGatewayIP},
			vmNetplanRoute{To: testVMPodCIDR, Via: vmPodGatewayIP},
		))
		// The underlay is given none: routing the cluster's ranges is the pod
		// interface's job, and a route there would be a second path to the same
		// destination at the metric that loses.
		Expect(underlay.Routes).To(BeEmpty())

		// The guest's resolver is the platform's, not the sum of it and whatever
		// each network's DHCP answer offered: the pod interface states it, and the
		// underlay — which is given no servers of its own, the platform's resolver
		// being the pod network's — refuses its answer's (§9.3).
		Expect(pod.DHCP4Overrides.UseDNS).NotTo(BeNil())
		Expect(*pod.DHCP4Overrides.UseDNS).To(BeFalse())
		Expect(underlay.DHCP4Overrides.UseDNS).NotTo(BeNil())
		Expect(*underlay.DHCP4Overrides.UseDNS).To(BeFalse())
	})

	It("routes no cluster range when the platform states none", func() {
		// An environment with an underlay but no cluster ranges is the operator
		// saying it has none to route: the guest then answers nothing it is asked
		// through the underlay, which is the state stood up before the ranges were
		// a value the platform states.
		network := vmNetworkData(underlayEnvironment(), []string{testVMDNSServer}, nil)
		Expect(network).NotTo(ContainSubstring("routes:"))
	})

	It("leaves the guest's resolver alone when the platform states no nameserver", func() {
		// An explicitly empty list is the operator saying to leave the guest's
		// resolver configuration alone, so neither the nameservers nor the key
		// that suppresses the DHCP answer may be written.
		network := vmNetworkData(vmTestEnvironment(), nil, []string{testVMServiceCIDR})
		Expect(network).NotTo(ContainSubstring("use-dns"))
		Expect(network).NotTo(ContainSubstring("nameservers"))
		// The default route is still ordered, with no underlay to order it against.
		Expect(network).To(ContainSubstring("route-metric"))
		// And with no underlay there is nothing to route the cluster's ranges
		// against: the guest has one default route and every client reaches it
		// through the pod network's own path, so the ranges are not written.
		Expect(network).NotTo(ContainSubstring("routes:"))
	})

	It("leaves the pod interface's identity alone when the underlay is added", func() {
		plain := vmTestEnvironment()
		attached := underlayEnvironment()

		// The pod interface's MAC is derived from the environment's name and its
		// role, so adding the underlay does not change the identity of the interface
		// the platform already publishes services over.
		Expect(vmInterfaceMAC(attached, vmPodInterfaceName)).To(Equal(vmInterfaceMAC(plain, vmPodInterfaceName)))
		for _, env := range []*aiv1alpha1.VMEnvironment{plain, attached} {
			vm := newVirtualMachine(env, true, nil)
			interfaces, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "domain", "devices", "interfaces")
			Expect(interfaces[0]).To(HaveKeyWithValue("macAddress", vmInterfaceMAC(env, vmPodInterfaceName)))
		}

		// One interface's address is never the other's, and neither is shared with
		// an environment of another name.
		other := vmTestEnvironment()
		other.Name = vmTestEnvName + "-other"
		derived := []string{
			vmInterfaceMAC(plain, vmPodInterfaceName),
			vmInterfaceMAC(plain, vmUnderlayInterfaceName),
			vmInterfaceMAC(other, vmPodInterfaceName),
		}
		Expect(derived[0]).NotTo(Equal(derived[1]))
		Expect(derived[0]).NotTo(Equal(derived[2]))

		// Nor with an environment of the same name in another namespace: their
		// addresses can come from one pool, whose NADs put both guests on one
		// bridge and VLAN, where a shared MAC is two guests answering for one
		// address.
		foreign := underlayEnvironment()
		foreign.Namespace = "another-team"
		Expect(vmInterfaceMAC(foreign, vmUnderlayInterfaceName)).NotTo(Equal(derived[1]))

		for _, mac := range derived {
			parsed, err := net.ParseMAC(mac)
			Expect(err).NotTo(HaveOccurred())
			// Locally administered and unicast, so it can never collide with a
			// vendor-assigned address.
			Expect(parsed[0] & 0x03).To(Equal(byte(0x02)))
		}
	})

	It("gives a guest that has already booted a new instance-id when the underlay is added", func() {
		plain := vmTestEnvironment()
		attached := underlayEnvironment()

		// Cloud-init applies networkdata once per instance, so an environment
		// whose netplan gains an interface needs a new instance-id or its next
		// start comes up without the configuration (::vmFirmwareUUID). The two
		// fixtures share an identity, so the interfaces are the whole difference.
		Expect(vmFirmwareUUID(attached, nil)).NotTo(Equal(vmFirmwareUUID(plain, nil)))
		// Stable for an unchanged spec, so an ordinary stop and start does not
		// re-run per-instance configuration.
		Expect(vmFirmwareUUID(attached, nil)).To(Equal(vmFirmwareUUID(attached.DeepCopy(), nil)))
		Expect(vmFirmwareUUID(plain, nil)).To(Equal(vmFirmwareUUID(plain.DeepCopy(), nil)))
	})
})
