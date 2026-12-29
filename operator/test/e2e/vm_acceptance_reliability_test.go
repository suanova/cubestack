//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/test/e2e/vmacceptance"
)

func acceptanceService(ctx context.Context, env *vmacceptance.Environment, name string) *corev1.Service {
	var svc corev1.Service
	err := acceptance.Client.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &svc)
	if err != nil {
		return nil
	}
	return &svc
}

func acceptanceLauncherPodIP(ctx context.Context, env *vmacceptance.Environment) string {
	pods, err := env.LauncherPods(ctx)
	if err != nil || len(pods) == 0 {
		return ""
	}
	return pods[0].Status.PodIP
}

var _ = Describe("VM acceptance isolation, fault, reliability and migration items",
	Label(vmacceptance.LabelAcceptance), Serial, func() {

		Describe("item 13: projects are isolated from each other",
			Label(vmacceptance.LabelItem(13)), func() {

				It("blocks cross-project SSH and underlay reachability", func(ctx SpecContext) {
					requireAcceptance()
					otherNS := acceptance.Namespace + "-other"
					Expect(acceptance.PrepareNamespace(ctx, otherNS)).To(Succeed())
					DeferCleanup(func() {
						cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
						defer cancel()
						_ = acceptance.RemoveNamespace(cleanupCtx, otherNS)
					})

					underlay := acceptance.UnderlayPool != ""
					envA := createAcceptanceEnv(ctx, "vm13-a", func(e *aiv1alpha1.VMEnvironment) {
						if underlay {
							e.Spec.Network = &aiv1alpha1.VMNetworkSpec{
								Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: acceptance.UnderlayPool},
							}
						}
					})
					Expect(envA.WaitReady(ctx)).To(Succeed(), "status A: %s", envA.Summary())
					envB := createAcceptanceEnvIn(ctx, otherNS, "vm13-b", nil)
					Expect(envB.WaitReady(ctx)).To(Succeed(), "status B: %s", envB.Summary())

					sessA := openAcceptanceSSH(ctx, envA)
					sessB := openAcceptanceSSH(ctx, envB)

					svcA := acceptanceService(ctx, envA, "vm-"+envA.Name+"-ssh")
					svcB := acceptanceService(ctx, envB, "vm-"+envB.Name+"-ssh")
					Expect(svcA).NotTo(BeNil(), "SSH Service for %s is missing", envA.Name)
					Expect(svcB).NotTo(BeNil(), "SSH Service for %s is missing", envB.Name)
					Expect(svcA.Spec.ClusterIP).NotTo(BeEmpty())
					Expect(svcB.Spec.ClusterIP).NotTo(BeEmpty())
					podIPB := acceptanceLauncherPodIP(ctx, envB)
					Expect(podIPB).NotTo(BeEmpty(), "launcher pod for %s has no IP", envB.Name)

					blocked := func(from string, sess *vmacceptance.Session, host string, port int, what string) {
						reachable, code := guestTCPReachable(ctx, sess, host, port)
						ExpectWithOffset(1, reachable).To(BeFalse(),
							"guest %s reached %s (%s:%d); projects must not reach each other", from, what, host, port)
						ExpectWithOffset(1, code).To(Equal(1))
					}
					// Project A must not reach project B's SSH service or pod.
					blocked("A", sessA, svcB.Spec.ClusterIP, 22, "project B SSH Service")
					blocked("A", sessA, podIPB, 22, "project B launcher pod")
					// Project B must not reach project A's SSH service or pod.
					podIPA := acceptanceLauncherPodIP(ctx, envA)
					Expect(podIPA).NotTo(BeEmpty(), "launcher pod for %s has no IP", envA.Name)
					blocked("B", sessB, svcA.Spec.ClusterIP, 22, "project A SSH Service")
					blocked("B", sessB, podIPA, 22, "project A launcher pod")

					underlayDetail := "underlay=not-configured"
					if underlay {
						ipA := envA.Object().Status.IP
						Expect(ipA).NotTo(BeEmpty(), "status.ip is empty for an underlay environment")
						blocked("B", sessB, ipA, 22, "project A underlay address")
						underlayDetail = fmt.Sprintf("B->A underlay %s:22 unreachable", ipA)
					}

					acceptance.Evidence.Pass(13, "cross-project L3 isolation", acceptanceCommand(13),
						fmt.Sprintf("A(ns=%s)->B ns=%s svc=%s pod=%s:22 unreachable; B->A svc=%s pod=%s:22 unreachable; %s",
							envA.Namespace, envB.Namespace, svcB.Spec.ClusterIP, podIPB,
							svcA.Spec.ClusterIP, podIPA, underlayDetail))
					acceptance.Evidence.Manual(13, "portal cross-project console/SSH/app authorization", "manual",
						"open project A's console, SSH and app links as a project B user in the portal; all must be denied; "+
							"record in the issue (README M13)")
				})
			})

		Describe("item 14: injected faults surface a Failed or Pending status with a reason",
			Label(vmacceptance.LabelItem(14), vmacceptance.LabelFault), func() {

				It("surfaces a create-time refusal", func(ctx SpecContext) {
					requireAcceptance()
					env := createAcceptanceEnv(ctx, "vm14-create", func(e *aiv1alpha1.VMEnvironment) {
						e.Spec.SystemDisk.Size = *qty("1Mi")
					})
					cond := waitAcceptedFalseReason(ctx, env, 2*time.Minute, "SystemDiskTooSmall")
					Expect(cond.Message).NotTo(BeEmpty())
					Expect(env.WaitUntil(ctx, 2*time.Minute, "Failed with SystemDiskTooSmall", func(e *aiv1alpha1.VMEnvironment) bool {
						return e.Status.Phase != nil && e.Status.Phase.Name == aiv1alpha1.VMPhaseFailed &&
							e.Status.Phase.Reason == "SystemDiskTooSmall" && e.Status.Phase.Message != ""
					})).To(Succeed(), "status: %s", env.Summary())
					Expect(env.Object().Status.Conditions).NotTo(BeEmpty())
					vmObj, err := env.VM(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(vmObj).To(BeNil(), "a refused environment must not render a VirtualMachine")

					acceptance.Evidence.Pass(14, "create failure", acceptanceCommand(14),
						fmt.Sprintf("systemDisk 1Mi -> Accepted=False/%s message=%q; phase=Failed/%s",
							cond.Reason, cond.Message, env.Object().Status.Phase.Message))
				})

				It("surfaces a scheduling failure", func(ctx SpecContext) {
					requireAcceptance()
					env := createAcceptanceEnv(ctx, "vm14-sched", func(e *aiv1alpha1.VMEnvironment) {
						e.Spec.NodeSelector = map[string]string{"cubestack.io/e2e-nonexistent": "true"}
					})
					Expect(env.WaitFailedOrPending(ctx, 5*time.Minute)).To(Succeed(), "status: %s", env.Summary())
					Expect(env.Refresh(ctx)).To(Succeed())
					phase := env.Object().Status.Phase
					Expect(phase).NotTo(BeNil())
					Expect(phase.Name).To(Equal(aiv1alpha1.VMPhasePending), "status: %s", env.Summary())
					Expect(phase.Reason).NotTo(BeEmpty())
					Expect(phase.Message).NotTo(BeEmpty())
					scheduled := env.Condition(aiv1alpha1.ConditionPodScheduled)
					Expect(scheduled).NotTo(BeNil(), "PodScheduled condition missing; status: %s", env.Summary())
					Expect(scheduled.Status).To(Equal(metav1.ConditionFalse))
					Expect([]string{"NotScheduled", "PodNotCreated"}).To(ContainElement(scheduled.Reason))
					Expect(scheduled.Message).NotTo(BeEmpty())
					accepted := env.Condition(aiv1alpha1.ConditionAccepted)
					Expect(accepted).NotTo(BeNil())
					Expect(accepted.Status).To(Equal(metav1.ConditionTrue),
						"an unschedulable guest is a valid spec; status: %s", env.Summary())

					acceptance.Evidence.Pass(14, "scheduling failure", acceptanceCommand(14),
						fmt.Sprintf("no matching node -> phase=Pending/%s message=%q; PodScheduled=False/%s message=%q",
							phase.Reason, phase.Message, scheduled.Reason, scheduled.Message))
				})

				It("surfaces an import failure", func(ctx SpecContext) {
					requireAcceptance()
					if acceptance.FailingImage == "" {
						acceptance.Evidence.Skip(14, "import failure", "VM_E2E_FAILING_IMAGE is not set")
						Skip("VM_E2E_FAILING_IMAGE is not set; publish a VMImage whose source cannot be imported")
					}
					diskSize := systemDiskForImage(ctx, acceptance.FailingImage)
					env := createAcceptanceEnv(ctx, "vm14-import", func(e *aiv1alpha1.VMEnvironment) {
						e.Spec.Image = acceptance.FailingImage
						e.Spec.SystemDisk.Size = diskSize
					})
					Expect(env.WaitUntil(ctx, acceptance.UpTimeout, "Failed with ImportFailed", func(e *aiv1alpha1.VMEnvironment) bool {
						if e.Status.Phase == nil || e.Status.Phase.Name != aiv1alpha1.VMPhaseFailed ||
							e.Status.Phase.Reason != "ImportFailed" || e.Status.Phase.Message == "" {
							return false
						}
						c := apimeta.FindStatusCondition(e.Status.Conditions, string(aiv1alpha1.ConditionStorageReady))
						return c != nil && c.Status == metav1.ConditionFalse && c.Reason == "ImportFailed" && c.Message != ""
					})).To(Succeed(), "status: %s", env.Summary())
					storage := env.Condition(aiv1alpha1.ConditionStorageReady)
					Expect(storage).NotTo(BeNil())
					Expect(storage.Message).NotTo(BeEmpty())
					sysDisk := env.Object().Status.SystemDisk
					Expect(sysDisk).NotTo(BeNil(), "status.systemDisk missing; status: %s", env.Summary())
					Expect(sysDisk.Message).NotTo(BeEmpty())

					acceptance.Evidence.Pass(14, "import failure", acceptanceCommand(14),
						fmt.Sprintf("image=%s -> phase=Failed/%s message=%q; StorageReady=False/%s message=%q; systemDisk.message=%q",
							acceptance.FailingImage, env.Object().Status.Phase.Reason, env.Object().Status.Phase.Message,
							storage.Reason, storage.Message, sysDisk.Message))
				})

				It("surfaces a passthrough (GPU) failure", func(ctx SpecContext) {
					requireAcceptance()
					if acceptance.Cluster.GPUCapacity >= 8 {
						acceptance.Evidence.Skip(14, "passthrough failure",
							fmt.Sprintf("GPUCapacity=%d; asking for one more exceeds the per-environment limit of 8",
								acceptance.Cluster.GPUCapacity))
						Skip("more than 8 GPUs is a create-time refusal, not a passthrough capacity refusal; fixture cannot force one")
					}
					want := int32(acceptance.Cluster.GPUCapacity + 1)
					image := acceptance.ImageName
					if acceptance.GPUImage != "" {
						image = acceptance.GPUImage
					}
					diskSize := systemDiskForImage(ctx, image)
					env := createAcceptanceEnv(ctx, "vm14-gpu", func(e *aiv1alpha1.VMEnvironment) {
						e.Spec.Image = image
						e.Spec.SystemDisk.Size = diskSize
						e.Spec.Resources.GPU = &aiv1alpha1.GPUSpec{
							Vendor: aiv1alpha1.AcceleratorVendorMetax,
							Count:  ptrInt32(want),
						}
					})
					allowed := []string{"InsufficientGpu", "GpuNotReadyOnNode", "GpuUnavailable"}
					Expect(env.WaitUntil(ctx, 5*time.Minute, "Pending with a GPU reason",
						func(e *aiv1alpha1.VMEnvironment) bool {
							if e.Status.Phase == nil || e.Status.Phase.Name != aiv1alpha1.VMPhasePending ||
								e.Status.Phase.Reason == "" || e.Status.Phase.Message == "" {
								return false
							}
							c := apimeta.FindStatusCondition(e.Status.Conditions, string(aiv1alpha1.ConditionPlatformReady))
							if c == nil || c.Status != metav1.ConditionFalse || c.Message == "" {
								return false
							}
							for _, r := range allowed {
								if c.Reason == r {
									return true
								}
							}
							return false
						})).To(Succeed(), "status: %s", env.Summary())
					platform := env.Condition(aiv1alpha1.ConditionPlatformReady)
					Expect(platform).NotTo(BeNil())
					vmi, err := env.VMI(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(vmi).To(BeNil(), "a guest waiting for GPU capacity must not render a VMI")

					acceptance.Evidence.Pass(14, "passthrough failure", acceptanceCommand(14),
						fmt.Sprintf("requested %d GPU(s) against GPUCapacity=%d -> phase=Pending/%s message=%q; PlatformReady=False/%s message=%q; no VMI",
							want, acceptance.Cluster.GPUCapacity, env.Object().Status.Phase.Reason,
							env.Object().Status.Phase.Message, platform.Reason, platform.Message))
				})

				It("surfaces a guest boot timeout", func(ctx SpecContext) {
					requireAcceptance()
					if acceptance.NoAgentImage == "" {
						acceptance.Evidence.Skip(14, "guest-boot failure", "VM_E2E_NO_AGENT_IMAGE is not set")
						Skip("VM_E2E_NO_AGENT_IMAGE is not set; publish a VMImage that declares guestAgent: true " +
							"but whose guest never runs the guest agent")
					}
					var img aiv1alpha1.VMImage
					Expect(acceptance.Client.Get(ctx, client.ObjectKey{Name: acceptance.NoAgentImage}, &img)).
						To(Succeed(), "reading VMImage %q", acceptance.NoAgentImage)
					Expect(img.Spec.GuestAgent).To(BeTrue(),
						"VM_E2E_NO_AGENT_IMAGE=%q has guestAgent=false; the boot-timeout path needs an image that "+
							"declares guestAgent: true but never connects", acceptance.NoAgentImage)
					diskSize := systemDiskForImage(ctx, acceptance.NoAgentImage)
					env := createAcceptanceEnv(ctx, "vm14-boot", func(e *aiv1alpha1.VMEnvironment) {
						e.Spec.Image = acceptance.NoAgentImage
						e.Spec.SystemDisk.Size = diskSize
					})
					wait := acceptance.Cluster.BootTimeout + 3*time.Minute
					Expect(env.WaitUntil(ctx, wait, "Failed with GuestBootTimeout", func(e *aiv1alpha1.VMEnvironment) bool {
						if e.Status.Phase == nil || e.Status.Phase.Name != aiv1alpha1.VMPhaseFailed ||
							e.Status.Phase.Reason != "GuestBootTimeout" || e.Status.Phase.Message == "" {
							return false
						}
						c := apimeta.FindStatusCondition(e.Status.Conditions, string(aiv1alpha1.ConditionGuestReady))
						return c != nil && c.Status == metav1.ConditionFalse && c.Reason == "GuestBootTimeout" && c.Message != ""
					})).To(Succeed(), "status: %s", env.Summary())
					guest := env.Condition(aiv1alpha1.ConditionGuestReady)
					Expect(guest).NotTo(BeNil())

					acceptance.Evidence.Pass(14, "guest-boot failure", acceptanceCommand(14),
						fmt.Sprintf("image=%s bootTimeout=%s -> phase=Failed/%s message=%q; GuestReady=False/%s message=%q",
							acceptance.NoAgentImage, acceptance.Cluster.BootTimeout, env.Object().Status.Phase.Reason,
							env.Object().Status.Phase.Message, guest.Reason, guest.Message))
				})
			})

		Describe("item 15: the controller and derived objects converge after disruption",
			Label(vmacceptance.LabelItem(15), vmacceptance.LabelDisruptive), func() {

				It("recovers from a controller restart, a deleted VirtualMachine and a deleted Service without leftovers",
					func(ctx SpecContext) {
						requireAcceptance()
						env := createAcceptanceEnv(ctx, "vm15-conv", nil)
						Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
						sess := openAcceptanceSSH(ctx, env)
						fingerprint := sess.Fingerprint()
						vmBefore, err := env.VM(ctx)
						Expect(err).NotTo(HaveOccurred())
						Expect(vmBefore).NotTo(BeNil())
						vmUID := vmBefore.GetUID()
						ipBefore := env.Object().Status.IP

						// 1. Restart the controller. Nothing about the guest changes.
						Expect(acceptance.RestartController(ctx, 5*time.Minute)).To(Succeed())
						Expect(env.WaitReadyWithin(ctx, 5*time.Minute)).To(Succeed(),
							"status after controller restart: %s", env.Summary())
						derived, err := env.DerivedObjects(ctx)
						Expect(err).NotTo(HaveOccurred())
						Expect(derived["VirtualMachine"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(derived))
						Expect(derived["VirtualMachineInstance"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(derived))
						Expect(derived["Pod"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(derived))
						vmAfter, err := env.VM(ctx)
						Expect(err).NotTo(HaveOccurred())
						Expect(vmAfter).NotTo(BeNil())
						Expect(vmAfter.GetUID()).To(Equal(vmUID), "the controller recreated the VirtualMachine on restart")
						sessAfterRestart := openAcceptanceSSH(ctx, env)
						Expect(sessAfterRestart.Fingerprint()).To(Equal(fingerprint), "guest host key changed after controller restart")
						Expect(env.Object().Status.IP).To(Equal(ipBefore))
						restartDetail := "restart: VM UID unchanged, 1 VM/VMI/pod, guest reachable"

						// 2. Delete the VirtualMachine. The controller rebuilds exactly one.
						Expect(acceptance.Client.Delete(ctx, vmAfter)).To(Succeed())
						deadline := time.Now().Add(5 * time.Minute)
						for {
							if env.WaitUntil(ctx, time.Second, "rebuilt VirtualMachine", func(e *aiv1alpha1.VMEnvironment) bool {
								return e.Status.Phase != nil && e.Status.Phase.Name == aiv1alpha1.VMPhaseRunning
							}) == nil {
								d, dErr := env.DerivedObjects(ctx)
								if dErr == nil && len(d["VirtualMachine"]) == 1 && len(d["VirtualMachineInstance"]) == 1 &&
									len(d["Pod"]) == 1 {
									vmNow, _ := env.VM(ctx)
									ready := env.Condition(aiv1alpha1.ConditionReady)
									if vmNow != nil && vmNow.GetUID() != vmUID && ready != nil &&
										ready.Status == metav1.ConditionTrue {
										break
									}
								}
							}
							if time.Now().After(deadline) {
								d, _ := env.DerivedObjects(ctx)
								ExpectWithOffset(1, false,
									"environment did not converge after VirtualMachine deletion: %s; derived: %s",
									env.Summary(), vmacceptance.SummaryDerived(d))
							}
							select {
							case <-ctx.Done():
								ExpectWithOffset(1, ctx.Err()).NotTo(HaveOccurred())
							case <-time.After(500 * time.Millisecond):
							}
						}
						vmRebuilt, err := env.VM(ctx)
						Expect(err).NotTo(HaveOccurred())
						Expect(vmRebuilt).NotTo(BeNil())
						Expect(vmRebuilt.GetUID()).NotTo(Equal(vmUID), "the VirtualMachine was not recreated")
						// The guest restarted with the rebuilt VM; wait for ssh to answer again.
						deadline = time.Now().Add(5 * time.Minute)
						for {
							sessProbe, probeErr := env.OpenSSH(ctx)
							if probeErr == nil {
								if out, runErr := sessProbe.RunOK(ctx, "id -un"); runErr == nil &&
									strings.TrimSpace(out) == "user" {
									break
								}
							}
							if time.Now().After(deadline) {
								ExpectWithOffset(1, probeErr).NotTo(HaveOccurred(),
									"guest did not become reachable after VirtualMachine rebuild; status: %s", env.Summary())
							}
							time.Sleep(2 * time.Second)
						}
						d, err := env.DerivedObjects(ctx)
						Expect(err).NotTo(HaveOccurred())
						Expect(d["VirtualMachine"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(d))
						Expect(d["VirtualMachineInstance"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(d))
						Expect(d["Pod"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(d))
						vmDetail := fmt.Sprintf("VM delete: rebuilt uid %s->%s, 1 VM/VMI/pod, guest reachable",
							vmUID, vmRebuilt.GetUID())

						// 3. Delete the SSH Service. The controller recreates it without
						// touching the guest.
						svcName := "vm-" + env.Name + "-ssh"
						svc := acceptanceService(ctx, env, svcName)
						Expect(svc).NotTo(BeNil(), "SSH Service %s is missing", svcName)
						svcUID := svc.UID
						Expect(acceptance.Client.Delete(ctx, svc)).To(Succeed())
						deadline = time.Now().Add(5 * time.Minute)
						for {
							rebuilt := acceptanceService(ctx, env, svcName)
							if rebuilt != nil && rebuilt.UID != svcUID && len(rebuilt.Spec.Ports) > 0 {
								break
							}
							if time.Now().After(deadline) {
								ExpectWithOffset(1, false, "SSH Service %s was not recreated within 5m", svcName)
							}
							time.Sleep(time.Second)
						}
						Expect(env.WaitReadyWithin(ctx, 5*time.Minute)).To(Succeed(),
							"status after Service delete: %s", env.Summary())
						d, err = env.DerivedObjects(ctx)
						Expect(err).NotTo(HaveOccurred())
						Expect(d["VirtualMachine"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(d))
						Expect(d["VirtualMachineInstance"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(d))
						Expect(d["Pod"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(d))
						Expect(d["Service"]).To(ContainElement(svcName), "derived: %s", vmacceptance.SummaryDerived(d))

						// 4. Deleting the environment leaves no orphans.
						Expect(env.Delete(ctx)).To(Succeed())
						Expect(env.WaitGone(ctx, 10*time.Minute)).To(Succeed())
						rest, err := env.WaitNoDerived(ctx, 5*time.Minute)
						Expect(err).NotTo(HaveOccurred())
						Expect(rest).To(BeEmpty(), "leftover derived objects after deletion: %s",
							vmacceptance.SummaryDerived(rest))

						acceptance.Evidence.Pass(15, "reliability convergence", acceptanceCommand(15),
							restartDetail+"; "+vmDetail+"; Service delete: recreated with new uid; "+
								"env delete: no leftover derived objects")
					})
			})

		Describe("item 16: air-gapped install and upgrade drill",
			Label(vmacceptance.LabelItem(16), vmacceptance.LabelManual), func() {

				It("is a manual procedure recorded in the issue", func(ctx SpecContext) {
					requireAcceptance()
					acceptance.Evidence.Manual(16, "air-gapped install and upgrade drill", "manual",
						"install with no internet, create an environment, run the upgrade drill and confirm existing "+
							"environments are untouched with no manual steps; see README M16")
					Skip("item 16 is a manual cluster-level drill; follow README M16 and record the evidence in the issue")
				})
			})

		Describe("item 17: live migration succeeds with the address unchanged or is explicitly refused",
			Label(vmacceptance.LabelItem(17)), func() {

				It("refuses a migration request while the guest is stopped", func(ctx SpecContext) {
					requireAcceptance()
					env := createAcceptanceEnv(ctx, "vm17-refuse", nil)
					Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
					Expect(env.Refresh(ctx)).To(Succeed())
					migratable := env.Condition(aiv1alpha1.ConditionLiveMigratable)
					Expect(migratable).NotTo(BeNil(), "LiveMigratable condition missing; status: %s", env.Summary())
					expectedReason := migratable.Reason
					if migratable.Status == metav1.ConditionTrue {
						expectedReason = "NotRunning"
					}
					Expect(expectedReason).NotTo(BeEmpty(), "LiveMigratable=False without a reason; status: %s", env.Summary())

					Expect(env.Stop(ctx)).To(Succeed())
					request := time.Now().UTC().Format(time.RFC3339)
					Expect(env.Update(ctx, func(e *aiv1alpha1.VMEnvironment) {
						if e.Annotations == nil {
							e.Annotations = map[string]string{}
						}
						e.Annotations[vmMigrateRequestedAnnotation] = request
					})).To(Succeed())
					Expect(env.WaitUntil(ctx, 3*time.Minute, "migration Rejected", func(e *aiv1alpha1.VMEnvironment) bool {
						m := e.Status.Migration
						return m != nil && m.Request == request && m.State == "Rejected" &&
							m.Reason == expectedReason && m.Message != ""
					})).To(Succeed(), "status: %s", env.Summary())
					mig := env.Object().Status.Migration
					Expect(mig).NotTo(BeNil())
					if expectedReason == "NotRunning" {
						Expect(mig.Message).To(Equal("The guest is not running on a node, so it cannot be live-migrated"))
					}
					Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseStopped),
						"a refused migration request must leave the phase untouched")
					d, err := env.DerivedObjects(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(d["VirtualMachineInstanceMigration"]).To(BeEmpty(),
						"a refused migration request must not create a migration object: %v", d["VirtualMachineInstanceMigration"])

					acceptance.Evidence.Pass(17, "migration refused while stopped", acceptanceCommand(17),
						fmt.Sprintf("request=%s -> state=Rejected reason=%s message=%q; phase=%s; no migration object",
							request, mig.Reason, mig.Message, env.Phase()))
				})

				It("refuses a migration request when no other node can host the guest", func(ctx SpecContext) {
					requireAcceptance()
					if acceptance.Cluster.NodeCount >= 2 {
						acceptance.Evidence.Skip(17, "migration refused without a target node",
							fmt.Sprintf("NodeCount=%d; a second node exists, so no-target refusal cannot be forced here",
								acceptance.Cluster.NodeCount))
						Skip("the cluster has more than one node; the no-target refusal is covered on single-node clusters")
					}
					env := createAcceptanceEnv(ctx, "vm17-notarget", nil)
					Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
					Expect(env.Refresh(ctx)).To(Succeed())
					migratable := env.Condition(aiv1alpha1.ConditionLiveMigratable)
					Expect(migratable).NotTo(BeNil())
					if migratable.Status != metav1.ConditionTrue {
						acceptance.Evidence.Skip(17, "migration refused without a target node",
							fmt.Sprintf("LiveMigratable=False/%s: %s", migratable.Reason, migratable.Message))
						Skip("the guest is not live-migratable (" + migratable.Reason + "), so the target refusal is not reached")
					}
					request := time.Now().UTC().Format(time.RFC3339)
					Expect(env.Update(ctx, func(e *aiv1alpha1.VMEnvironment) {
						if e.Annotations == nil {
							e.Annotations = map[string]string{}
						}
						e.Annotations[vmMigrateRequestedAnnotation] = request
					})).To(Succeed())
					allowed := []string{"NoCompatibleNode", "SubnetMismatch"}
					Expect(env.WaitUntil(ctx, 3*time.Minute, "migration Rejected without a target", func(e *aiv1alpha1.VMEnvironment) bool {
						m := e.Status.Migration
						if m == nil || m.Request != request || m.State != "Rejected" || m.Message == "" {
							return false
						}
						for _, r := range allowed {
							if m.Reason == r {
								return true
							}
						}
						return false
					})).To(Succeed(), "status: %s", env.Summary())
					mig := env.Object().Status.Migration
					Expect(mig).NotTo(BeNil())
					Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseRunning),
						"a refused migration request must leave the running guest untouched")
					d, err := env.DerivedObjects(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(d["VirtualMachineInstanceMigration"]).To(BeEmpty())

					acceptance.Evidence.Pass(17, "migration refused without a target node", acceptanceCommand(17),
						fmt.Sprintf("single node -> state=Rejected reason=%s message=%q; phase stayed Running; no migration object",
							mig.Reason, mig.Message))
				})

				It("migrates the guest to another node with the address unchanged", func(ctx SpecContext) {
					requireAcceptance()
					if acceptance.Cluster.NodeCount < 2 {
						acceptance.Evidence.Skip(17, "live migration succeeds",
							fmt.Sprintf("NodeCount=%d; a live migration needs a second schedulable node", acceptance.Cluster.NodeCount))
						Skip("the cluster has one node; a live migration needs a second schedulable node")
					}
					env := createAcceptanceEnv(ctx, "vm17-migrate", func(e *aiv1alpha1.VMEnvironment) {
						if acceptance.UnderlayPool != "" {
							e.Spec.Network = &aiv1alpha1.VMNetworkSpec{
								Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: acceptance.UnderlayPool},
							}
						}
					})
					Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
					Expect(env.Refresh(ctx)).To(Succeed())
					migratable := env.Condition(aiv1alpha1.ConditionLiveMigratable)
					Expect(migratable).NotTo(BeNil(), "LiveMigratable condition missing; status: %s", env.Summary())
					if migratable.Status != metav1.ConditionTrue {
						acceptance.Evidence.Skip(17, "live migration succeeds",
							fmt.Sprintf("LiveMigratable=False/%s: %s", migratable.Reason, migratable.Message))
						Skip("the guest is not live-migratable: " + migratable.Reason + ": " + migratable.Message)
					}
					sourceNode := env.Object().Status.Node
					Expect(sourceNode).NotTo(BeEmpty())
					ipBefore := env.Object().Status.IP
					sess := openAcceptanceSSH(ctx, env)
					fingerprint := sess.Fingerprint()
					marker := "migration-marker-ok"
					guestWriteMarker(ctx, sess, "/root/vm17-marker", marker)

					request := time.Now().UTC().Format(time.RFC3339)
					start := time.Now()
					Expect(env.Update(ctx, func(e *aiv1alpha1.VMEnvironment) {
						if e.Annotations == nil {
							e.Annotations = map[string]string{}
						}
						e.Annotations[vmMigrateRequestedAnnotation] = request
					})).To(Succeed())
					Expect(env.WaitUntil(ctx, acceptance.UpTimeout, "migration terminal state", func(e *aiv1alpha1.VMEnvironment) bool {
						m := e.Status.Migration
						if m == nil || m.Request != request {
							return false
						}
						switch m.State {
						case "Succeeded", "Failed", "Rejected":
							return true
						}
						return false
					})).To(Succeed(), "status: %s", env.Summary())
					mig := env.Object().Status.Migration
					Expect(mig).NotTo(BeNil())

					switch mig.State {
					case "Rejected":
						Expect([]string{"NoCompatibleNode", "SubnetMismatch"}).To(ContainElement(mig.Reason),
							"unexpected migration rejection: %s: %s", mig.Reason, mig.Message)
						Expect(mig.Message).NotTo(BeEmpty())
						d, err := env.DerivedObjects(ctx)
						Expect(err).NotTo(HaveOccurred())
						Expect(d["VirtualMachineInstanceMigration"]).To(BeEmpty())
						acceptance.Evidence.Pass(17, "live migration explicitly refused", acceptanceCommand(17),
							fmt.Sprintf("request=%s -> explicit refusal reason=%s message=%q; guest stayed on %s",
								request, mig.Reason, mig.Message, sourceNode))
					case "Failed":
						ExpectWithOffset(1, false, "live migration failed: reason=%s message=%q",
							mig.Reason, mig.Message)
					case "Succeeded":
						Expect(mig.TargetNode).NotTo(BeEmpty(), "migration Succeeded without a target node")
						Expect(mig.TargetNode).NotTo(Equal(sourceNode), "the guest was not moved to another node")
						Expect(env.WaitUntil(ctx, 2*time.Minute, "node "+mig.TargetNode, func(e *aiv1alpha1.VMEnvironment) bool {
							return e.Status.Node == mig.TargetNode
						})).To(Succeed(), "status: %s", env.Summary())
						if acceptance.UnderlayPool != "" {
							Expect(env.Object().Status.IP).To(Equal(ipBefore),
								"the underlay address changed across live migration")
						}
						sessAfter := openAcceptanceSSH(ctx, env)
						Expect(sessAfter.Fingerprint()).To(Equal(fingerprint),
							"the guest host key changed across live migration")
						Expect(guestReadMarker(ctx, sessAfter, "/root/vm17-marker")).To(Equal(marker),
							"guest disk content did not survive live migration")
						d, err := env.DerivedObjects(ctx)
						Expect(err).NotTo(HaveOccurred())
						Expect(d["VirtualMachine"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(d))
						Expect(d["VirtualMachineInstance"]).To(HaveLen(1), "derived: %s", vmacceptance.SummaryDerived(d))
						ipDetail := "ip=pod-network(unchanged service)"
						if acceptance.UnderlayPool != "" {
							ipDetail = fmt.Sprintf("ip=%s unchanged", ipBefore)
						}
						acceptance.Evidence.Pass(17, "live migration succeeds", acceptanceCommand(17),
							fmt.Sprintf("%s->%s in %s; %s; hostkey unchanged; marker=%s; 1 VM/VMI",
								sourceNode, mig.TargetNode, time.Since(start).Round(time.Second), ipDetail, marker))
					default:
						ExpectWithOffset(1, false, "unexpected migration state %q", mig.State)
					}
				})
			})

		Describe("item 18: node failure rebuilds the guest per VM-DEV-29",
			Label(vmacceptance.LabelItem(18), vmacceptance.LabelManual), func() {

				It("is a manual procedure pending the rebuild implementation", func(ctx SpecContext) {
					requireAcceptance()
					acceptance.Evidence.Manual(18, "node-failure automatic rebuild", "manual",
						"node-failure rebuild per VM-DEV-29 is implemented by the pending rebuild change (#524/#700); "+
							"drain or power off the guest's node and record the rebuild evidence in the issue; see README M18")
					Skip("item 18 is a manual node-failure drill (VM-DEV-29 rebuild pending #524/#700); see README M18")
				})
			})
	})
