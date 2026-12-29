//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/test/e2e/vmacceptance"
)

var _ = Describe("VM acceptance lifecycle items", Label(vmacceptance.LabelAcceptance), Serial, func() {

	Describe("item 1: an image-ready VM becomes Running/Ready and reports import progress",
		Label(vmacceptance.LabelItem(1)), func() {

			It("reaches Running/Ready within the P95 budget and reports import progress", func(ctx SpecContext) {
				requireAcceptance()
				var durations []time.Duration
				maxProgress := int32(-1)
				progressObserved := false

				for i := 0; i < acceptance.UpSamples; i++ {
					name := fmt.Sprintf("vm01-up-%d", i+1)
					start := time.Now()
					env, err := acceptance.Create(ctx, name, nil)
					ExpectWithOffset(1, err).NotTo(HaveOccurred())
					registerAcceptanceCleanup(env)

					deadline := time.Now().Add(acceptance.UpTimeout)
					var lastErr error
					for {
						if err := env.Refresh(ctx); err != nil {
							lastErr = err
						} else {
							o := env.Object()
							if o.Status.SystemDisk != nil && o.Status.SystemDisk.ImportProgress != nil {
								progressObserved = true
								if *o.Status.SystemDisk.ImportProgress > maxProgress {
									maxProgress = *o.Status.SystemDisk.ImportProgress
								}
							}
							if env.Phase() == aiv1alpha1.VMPhaseFailed {
								ExpectWithOffset(1, false, "environment %s failed before Ready: %s", name, env.Summary())
							}
							if env.Phase() == aiv1alpha1.VMPhaseRunning {
								ready := env.Condition(aiv1alpha1.ConditionReady)
								if ready != nil && ready.Status == metav1.ConditionTrue && len(o.Status.Endpoints) > 0 {
									ExpectWithOffset(1, o.Status.Phase.LastTransitionTime).NotTo(BeNil(),
										"status.phase.lastTransitionTime is empty on a Running environment")
									break
								}
							}
						}
						if time.Now().After(deadline) {
							ExpectWithOffset(1, false, "timed out after %s waiting for %s to become Running/Ready (last error %v): %s",
								acceptance.UpTimeout, name, lastErr, env.Summary())
						}
						select {
						case <-ctx.Done():
							ExpectWithOffset(1, ctx.Err()).NotTo(HaveOccurred())
						case <-time.After(500 * time.Millisecond):
						}
					}
					elapsed := time.Since(start)
					durations = append(durations, elapsed)

					ExpectWithOffset(1, env.Delete(ctx)).To(Succeed())
					ExpectWithOffset(1, env.WaitGone(ctx, 8*time.Minute)).To(Succeed())
				}

				summary := fmt.Sprintf("%s limit=%s importProgressObserved=%t maxImportProgress=%d",
					describeDurations(durations), vmAcceptanceUpLimit, progressObserved, maxProgress)
				ExpectWithOffset(1, p95(durations)).To(BeNumerically("<=", vmAcceptanceUpLimit),
					"P95 create-to-Ready over %d samples exceeded %s: %s",
					len(durations), vmAcceptanceUpLimit, summary)
				acceptance.Evidence.Pass(1, "image-ready VM up",
					acceptanceCommand(1)+" (VM_E2E_TIMING_SAMPLES="+strconv.Itoa(acceptance.UpSamples)+")", summary)
			})
		})

	Describe("item 2: the phase, conditions and endpoints of a Running guest agree",
		Label(vmacceptance.LabelItem(2)), func() {

			It("reports consistent status while Running and after Stopped", func(ctx SpecContext) {
				requireAcceptance()
				env := createAcceptanceEnv(ctx, "vm02-semantics", nil)
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())

				o := env.Object()
				Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseRunning))
				Expect(o.Status.ObservedGeneration).To(Equal(o.Generation))
				Expect(o.Status.Phase).NotTo(BeNil())
				Expect(o.Status.Phase.LastTransitionTime).NotTo(BeNil())
				Expect(o.Status.Node).NotTo(BeEmpty())
				Expect(env.EndpointNames()).To(ContainElements("ssh", "vnc", "serial"))
				for _, name := range env.EndpointNames() {
					ep, ok := env.Endpoint(name)
					Expect(ok).To(BeTrue())
					Expect(ep.Address).NotTo(BeEmpty(), "endpoint %s has an empty address", name)
				}
				for _, ct := range []aiv1alpha1.ConditionType{
					aiv1alpha1.ConditionAccepted,
					aiv1alpha1.ConditionReady,
					aiv1alpha1.ConditionPlatformReady,
					aiv1alpha1.ConditionAssetsReady,
					aiv1alpha1.ConditionStorageReady,
					aiv1alpha1.ConditionGuestReady,
					aiv1alpha1.ConditionRouteReady,
				} {
					c := env.Condition(ct)
					Expect(c).NotTo(BeNil(), "condition %s is missing", ct)
					Expect(c.Status).To(Equal(metav1.ConditionTrue), "condition %s: %s: %s", ct, c.Reason, c.Message)
					Expect(c.Reason).NotTo(BeEmpty(), "condition %s has no reason", ct)
				}
				Expect(o.Status.SystemDisk).NotTo(BeNil(), "status.systemDisk is empty on a Running guest")
				Expect(o.Status.SystemDisk.Phase).To(Equal("Ready"))
				Expect(o.Status.SystemDisk.Provisioned).To(BeTrue())

				// Two reads a few seconds apart must describe the same area.
				before := append([]string(nil), env.EndpointNames()...)
				time.Sleep(3 * time.Second)
				Expect(env.Refresh(ctx)).To(Succeed())
				Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseRunning))
				Expect(env.EndpointNames()).To(Equal(before))
				Expect(env.Condition(aiv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))

				Expect(env.Stop(ctx)).To(Succeed())
				Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseStopped))
				Expect(env.Object().Status.Endpoints).To(BeEmpty())
				Expect(env.Object().Status.Phase.LastTransitionTime).NotTo(BeNil())
				ready := env.Condition(aiv1alpha1.ConditionReady)
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).NotTo(BeEmpty())

				time.Sleep(3 * time.Second)
				Expect(env.Refresh(ctx)).To(Succeed())
				Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseStopped))
				Expect(env.Object().Status.Endpoints).To(BeEmpty())

				acceptance.Evidence.Pass(2, "same-area status semantics", acceptanceCommand(2),
					"Running: Ready/Accepted/PlatformReady/AssetsReady/StorageReady/GuestReady/RouteReady=True, "+
						"endpoints=[ssh vnc serial], systemDisk=Ready/Provisioned; Stopped: phase=Stopped endpoints=[] Ready=False")
			})
		})

	Describe("item 3: the console is published behind the console proxy",
		Label(vmacceptance.LabelItem(3)), func() {

			It("publishes VNC and serial endpoints that require an authenticated session", func(ctx SpecContext) {
				requireAcceptance()
				env := createAcceptanceEnv(ctx, "vm03-console", nil)
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())

				vnc, ok := env.Endpoint("vnc")
				Expect(ok).To(BeTrue(), "vnc endpoint missing; have %v", env.EndpointNames())
				serial, ok := env.Endpoint("serial")
				Expect(ok).To(BeTrue(), "serial endpoint missing; have %v", env.EndpointNames())
				Expect(vnc.Address).To(HavePrefix("vnc://"))
				Expect(serial.Address).To(HavePrefix("serial://"))

				route, err := env.ConsoleRoute(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(route).NotTo(BeNil(), "the console HTTPRoute was not published in the console proxy namespace")

				probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				status, _, err := httpGet(probeCtx, "http://"+strings.TrimPrefix(vnc.Address, "vnc://"))
				Expect(err).NotTo(HaveOccurred())
				Expect(status).To(Equal(http.StatusUnauthorized),
					"an unauthenticated GET to the VNC console path must be refused with 401")

				status, _, err = httpGet(probeCtx, "http://"+strings.TrimPrefix(serial.Address, "serial://"))
				Expect(err).NotTo(HaveOccurred())
				Expect(status).To(Equal(http.StatusUnauthorized),
					"an unauthenticated GET to the serial console path must be refused with 401")

				// A mismatched Origin is refused even before the session check.
				req, err := http.NewRequestWithContext(probeCtx, http.MethodGet,
					"http://"+strings.TrimPrefix(vnc.Address, "vnc://"), nil)
				Expect(err).NotTo(HaveOccurred())
				req.Header.Set("Origin", "https://evil.example.invalid")
				resp, err := acceptance.Dialer.HTTPClient().Do(req)
				Expect(err).NotTo(HaveOccurred())
				_ = resp.Body.Close()
				Expect(resp.StatusCode).To(Equal(http.StatusForbidden),
					"a cross-origin console request must be refused with 403")

				acceptance.Evidence.Pass(3, "console endpoints and auth gate", acceptanceCommand(3),
					fmt.Sprintf("vnc=%s serial=%s route=%s/%s; unauthenticated GET vnc=401 serial=401, mismatched Origin=403",
						vnc.Address, serial.Address, acceptance.Cluster.ConsoleProxyNamespace, route.GetName()))
				acceptance.Evidence.Manual(3, "portal browser VNC/serial login", "manual",
					"Open the environment's Console in the portal and log in over both VNC and serial in a browser "+
						"(no client or kubeconfig); record the result in the issue — see README manual procedure M3")
			})
		})

	Describe("item 4: SSH is reachable at the status address and keeps its host key",
		Label(vmacceptance.LabelItem(4)), func() {

			It("logs in with the published address and presents the same host key across stop/start", func(ctx SpecContext) {
				requireAcceptance()
				env := createAcceptanceEnv(ctx, "vm04-ssh", nil)
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())

				ep, ok := env.Endpoint("ssh")
				Expect(ok).To(BeTrue(), "ssh endpoint missing; have %v", env.EndpointNames())
				target, err := vmacceptance.ParseSSHAddress(ep.Address)
				Expect(err).NotTo(HaveOccurred())
				Expect(target.User).To(Equal("user"))
				Expect(target.Host).NotTo(BeEmpty())
				Expect(target.Port).NotTo(BeEmpty())

				sess1 := openAcceptanceSSH(ctx, env)
				Expect(guestRunOK(ctx, sess1, "id -un")).To(Equal("user\n"))
				fp1 := sess1.Fingerprint()
				Expect(fp1).NotTo(BeEmpty())

				Expect(env.Stop(ctx)).To(Succeed())
				_, stillPublished := env.Endpoint("ssh")
				Expect(stillPublished).To(BeFalse(), "ssh endpoint must be withheld while Stopped")

				Expect(env.SetRunning(ctx, true)).To(Succeed())
				Expect(env.WaitReady(ctx)).To(Succeed(), "status after restart: %s", env.Summary())

				ep2, ok := env.Endpoint("ssh")
				Expect(ok).To(BeTrue())
				target2, err := vmacceptance.ParseSSHAddress(ep2.Address)
				Expect(err).NotTo(HaveOccurred())
				Expect(target2.Addr()).To(Equal(target.Addr()), "ssh endpoint address changed across stop/start")

				sess2 := openAcceptanceSSH(ctx, env)
				Expect(guestRunOK(ctx, sess2, "id -un")).To(Equal("user\n"))
				fp2 := sess2.Fingerprint()
				Expect(fp2).To(Equal(fp1), "guest host key changed across stop/start")

				acceptance.Evidence.Pass(4, "ssh address login and host key stability", acceptanceCommand(4),
					fmt.Sprintf("address=%s user=%s hostKey=%s stableAcrossStopStart=true", ep.Address, target.User, fp1))
			})
		})

	Describe("item 5: stopping the guest releases compute and retains the disk",
		Label(vmacceptance.LabelItem(5)), func() {

			It("stops the guest, removes its pods and keeps the root disk", func(ctx SpecContext) {
				requireAcceptance()
				env := createAcceptanceEnv(ctx, "vm05-stop", nil)
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())

				vmObj, err := env.VM(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(vmObj).NotTo(BeNil())
				vmiObj, err := env.VMI(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(vmiObj).NotTo(BeNil())
				pods, err := env.LauncherPods(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(pods).To(HaveLen(1))
				podName := pods[0].Name
				nodeName := pods[0].Spec.NodeName
				Expect(nodeName).NotTo(BeEmpty())

				Expect(env.Stop(ctx)).To(Succeed())
				// WaitStopped sees the phase; the instance and its pod must also be gone
				// before the compute is truly released.
				deadline := time.Now().Add(acceptance.StopTimeout + 2*time.Minute)
				for {
					vmi, err := env.VMI(ctx)
					Expect(err).NotTo(HaveOccurred())
					left, err := env.LauncherPods(ctx)
					Expect(err).NotTo(HaveOccurred())
					if vmi == nil && len(left) == 0 {
						break
					}
					if time.Now().After(deadline) {
						var names []string
						for i := range left {
							names = append(names, left[i].Name)
						}
						ExpectWithOffset(1, false,
							"after stop the guest is still running: VMI present=%t, launcher pods=%v; status: %s",
							vmi != nil, names, env.Summary())
					}
					select {
					case <-ctx.Done():
						ExpectWithOffset(1, ctx.Err()).NotTo(HaveOccurred())
					case <-time.After(time.Second):
					}
				}

				Expect(env.Refresh(ctx)).To(Succeed())
				Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseStopped))
				Expect(env.Object().Status.Endpoints).To(BeEmpty())
				vmAfter, err := env.VM(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(vmAfter).NotTo(BeNil(), "the VirtualMachine record must remain for a stopped environment")
				running, found, err := unstructured.NestedBool(vmAfter.Object, "spec", "running")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())
				Expect(running).To(BeFalse(), "spec.running on the VirtualMachine must be false after stop")

				pvc, err := env.PVC(ctx, env.Name+"-rootdisk")
				Expect(err).NotTo(HaveOccurred())
				Expect(pvc).NotTo(BeNil(), "the system disk PVC must be retained after stop")
				Expect(pvc.Status.Phase).To(Equal(corev1.ClaimBound))
				Expect(env.Object().Status.SystemDisk).NotTo(BeNil())
				Expect(env.Object().Status.SystemDisk.Phase).To(Equal("Ready"))

				acceptance.Evidence.Pass(5, "stop releases compute and retains disk", acceptanceCommand(5),
					fmt.Sprintf("pod=%s node=%s gone after stop; VMI=nil; VM record present running=false; PVC %s Bound",
						podName, nodeName, pvc.Name))
			})
		})

	Describe("item 6: restart preserves data and the fixed underlay address",
		Label(vmacceptance.LabelItem(6)), func() {

			It("keeps an owned block data disk's data across stop/start and meets the start P95", func(ctx SpecContext) {
				requireAcceptance()
				env := createAcceptanceEnv(ctx, "vm06-restart", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{
						Name:      "data",
						Type:      aiv1alpha1.VMDataDiskBlock,
						Size:      qty("5Gi"),
						MountPath: "/data",
					}}
				})
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
				sess := openAcceptanceSSH(ctx, env)
				guestWaitMount(ctx, sess, "/data", 2*time.Minute)

				marker := "restart-data-ok"
				guestWriteMarker(ctx, sess, "/data/vm06-marker", marker)
				Expect(guestReadMarker(ctx, sess, "/data/vm06-marker")).To(Equal(marker))

				var durations []time.Duration
				for i := 0; i < acceptance.StartSamples; i++ {
					Expect(env.Stop(ctx)).To(Succeed())
					Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseStopped))
					start := time.Now()
					Expect(env.SetRunning(ctx, true)).To(Succeed())
					Expect(env.WaitReady(ctx)).To(Succeed(), "status after start %d: %s", i+1, env.Summary())
					durations = append(durations, time.Since(start))

					guestWaitMount(ctx, sess, "/data", 2*time.Minute)
					Expect(guestReadMarker(ctx, sess, "/data/vm06-marker")).To(Equal(marker),
						"marker on /data did not survive stop/start %d", i+1)
				}

				summary := fmt.Sprintf("%s limit=%s marker=%s", describeDurations(durations), vmStartLimit, marker)
				ExpectWithOffset(1, p95(durations)).To(BeNumerically("<=", vmStartLimit),
					"P95 Stopped-to-Running over %d samples exceeded %s: %s",
					len(durations), vmStartLimit, summary)
				acceptance.Evidence.Pass(6, "restart keeps data and start P95", acceptanceCommand(6)+
					" (VM_E2E_START_SAMPLES="+strconv.Itoa(acceptance.StartSamples)+")", summary)
			})

			It("keeps the underlay fixed IP across stop/start", Label(vmacceptance.LabelUnderlay), func(ctx SpecContext) {
				requireAcceptance()
				if acceptance.UnderlayPool == "" {
					acceptance.Evidence.Skip(6, "underlay fixed IP across stop/start",
						"VM_E2E_UNDERLAY_POOL is not set")
					Skip("VM_E2E_UNDERLAY_POOL is not set; the underlay fixed-IP case needs a pool that admits this run namespace")
				}
				env := createAcceptanceEnv(ctx, "vm06-underlay", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.Network = &aiv1alpha1.VMNetworkSpec{
						Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: acceptance.UnderlayPool},
					}
				})
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
				ip1 := env.Object().Status.IP
				Expect(ip1).NotTo(BeEmpty(), "status.ip is empty for an underlay environment")

				claimName := env.Name + "-ip"
				claim, err := env.IPClaim(ctx, claimName)
				Expect(err).NotTo(HaveOccurred())
				Expect(claim).NotTo(BeNil(), "IPClaim %s is missing", claimName)
				Expect(claim.Status.AssignedIP).To(Equal(ip1))

				sess := openAcceptanceSSH(ctx, env)
				addrs := guestRunOK(ctx, sess, "ip -4 -o addr show")
				Expect(addrs).To(ContainSubstring(ip1), "the guest does not carry its published underlay address")

				Expect(env.Stop(ctx)).To(Succeed())
				Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseStopped))
				Expect(env.SetRunning(ctx, true)).To(Succeed())
				Expect(env.WaitReady(ctx)).To(Succeed(), "status after restart: %s", env.Summary())
				ip2 := env.Object().Status.IP
				Expect(ip2).To(Equal(ip1), "the underlay address changed across stop/start")

				claim2, err := env.IPClaim(ctx, claimName)
				Expect(err).NotTo(HaveOccurred())
				Expect(claim2).NotTo(BeNil())
				Expect(claim2.Status.AssignedIP).To(Equal(ip1))
				addrs2 := guestRunOK(ctx, sess, "ip -4 -o addr show")
				Expect(addrs2).To(ContainSubstring(ip1))

				acceptance.Evidence.Pass(6, "underlay fixed IP across stop/start", acceptanceCommand(6),
					fmt.Sprintf("pool=%s ip=%s claim=%s assignedIP=%s unchanged across stop/start=true",
						acceptance.UnderlayPool, ip1, claimName, claim.Status.AssignedIP))
			})
		})

	Describe("item 10: imported system disks boot and import failures are readable",
		Label(vmacceptance.LabelItem(10)), func() {

			It("boots the imported system disk and accepts SSH", func(ctx SpecContext) {
				requireAcceptance()
				env := createAcceptanceEnv(ctx, "vm10-import", nil)
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
				sess := openAcceptanceSSH(ctx, env)
				uname := strings.TrimSpace(guestRunOK(ctx, sess, "uname -sr"))
				Expect(uname).NotTo(BeEmpty())
				Expect(guestRunOK(ctx, sess, "id -un")).To(Equal("user\n"))

				disk := env.Object().Status.SystemDisk
				Expect(disk).NotTo(BeNil())
				Expect(disk.Phase).To(Equal("Ready"))
				Expect(disk.Provisioned).To(BeTrue())
				Expect(disk.PVCName).NotTo(BeEmpty())
				rootClaim := env.Name + "-rootdisk"
				pvc, err := env.PVC(ctx, rootClaim)
				Expect(err).NotTo(HaveOccurred())
				Expect(pvc).NotTo(BeNil(), "root PVC %s is missing", rootClaim)
				Expect(pvc.Status.Phase).To(Equal(corev1.ClaimBound))

				acceptance.Evidence.Pass(10, "imported system disk boots", acceptanceCommand(10),
					fmt.Sprintf("image=%s systemDisk=%s phase=Ready provisioned=true pvc=%s Bound kernel=%q sshUser=user",
						acceptance.ImageName, disk.PVCName, pvc.Name, uname))
			})

			It("reports StorageReady=False with a readable import failure", func(ctx SpecContext) {
				requireAcceptance()
				if acceptance.FailingImage == "" {
					acceptance.Evidence.Skip(10, "import failure is readable",
						"VM_E2E_FAILING_IMAGE is not set")
					Skip("VM_E2E_FAILING_IMAGE is not set; point it at a VMImage whose source cannot be imported")
				}
				var failing aiv1alpha1.VMImage
				Expect(acceptance.Client.Get(ctx, client.ObjectKey{Name: acceptance.FailingImage}, &failing)).
					To(Succeed(), "reading the failing-import VMImage %q", acceptance.FailingImage)
				size := acceptance.SystemDiskSize()
				if failing.Spec.MinSystemDisk.Cmp(size) > 0 {
					size = failing.Spec.MinSystemDisk.DeepCopy()
				}
				env := createAcceptanceEnv(ctx, "vm10-failimport", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.Image = acceptance.FailingImage
					e.Spec.SystemDisk.Size = size
				})
				err := env.WaitUntil(ctx, acceptance.UpTimeout, "StorageReady=False with an import failure reason",
					func(e *aiv1alpha1.VMEnvironment) bool {
						if e.Status.Phase == nil || e.Status.Phase.Name != aiv1alpha1.VMPhaseFailed {
							return false
						}
						c := apimeta.FindStatusCondition(e.Status.Conditions, string(aiv1alpha1.ConditionStorageReady))
						return c != nil && c.Status == metav1.ConditionFalse && c.Reason != "" && c.Message != "" &&
							e.Status.Phase.Reason != "" && e.Status.Phase.Message != ""
					})
				Expect(err).NotTo(HaveOccurred(), "status: %s", env.Summary())

				storage := env.Condition(aiv1alpha1.ConditionStorageReady)
				Expect(storage.Reason).To(Equal("ImportFailed"))
				Expect(storage.Message).NotTo(BeEmpty())
				phase := env.Object().Status.Phase
				Expect(phase.Reason).To(Equal("ImportFailed"))
				Expect(phase.Message).NotTo(BeEmpty())
				Expect(env.Object().Status.SystemDisk).NotTo(BeNil())
				Expect(env.Object().Status.SystemDisk.Message).NotTo(BeEmpty())

				acceptance.Evidence.Pass(10, "import failure is readable", acceptanceCommand(10),
					fmt.Sprintf("image=%s phase=Failed/%s phaseMessage=%q StorageReady=False/%s storageMessage=%q",
						acceptance.FailingImage, phase.Reason, phase.Message, storage.Reason, storage.Message))
			})
		})

	Describe("item 19: offline resize grows disks visibly in the guest",
		Label(vmacceptance.LabelItem(19)), func() {

			It("grows system and data disks while stopped and refuses shrink and online resize", func(ctx SpecContext) {
				requireAcceptance()
				minSys := acceptance.SystemDiskSize()
				sysSize := minSys.DeepCopy()
				sysSize.Add(resource.MustParse("5Gi"))
				growSys := sysSize.DeepCopy()
				growSys.Add(resource.MustParse("5Gi"))
				shrinkSys := sysSize.DeepCopy()
				shrinkSys.Sub(resource.MustParse("5Gi"))
				dataSize := resource.MustParse("5Gi")
				growData := resource.MustParse("10Gi")

				env := createAcceptanceEnv(ctx, "vm19-resize", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.SystemDisk.Size = sysSize
					e.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{
						Name:      "vol",
						Type:      aiv1alpha1.VMDataDiskBlock,
						Size:      qty(dataSize.String()),
						MountPath: "/data",
					}}
				})
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
				sess := openAcceptanceSSH(ctx, env)
				guestWaitMount(ctx, sess, "/data", 2*time.Minute)
				marker := "resize-data-ok"
				guestWriteMarker(ctx, sess, "/data/vm19-marker", marker)

				// A grow while running is refused and the refused spec does not apply.
				Expect(env.Update(ctx, func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.SystemDisk.Size = growSys.DeepCopy()
				})).To(Succeed())
				online := waitAcceptedFalseReason(ctx, env, 2*time.Minute, "StopRequiredForResize")
				Expect(online.Message).NotTo(BeEmpty())
				Expect(env.Update(ctx, func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.SystemDisk.Size = sysSize.DeepCopy()
				})).To(Succeed())
				waitAcceptedTrue(ctx, env, 2*time.Minute)
				Expect(env.WaitReady(ctx)).To(Succeed(), "status after clearing online resize refusal: %s", env.Summary())

				// A shrink while stopped is refused.
				Expect(env.Stop(ctx)).To(Succeed())
				Expect(env.Update(ctx, func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.SystemDisk.Size = shrinkSys.DeepCopy()
				})).To(Succeed())
				shrink := waitAcceptedFalseReason(ctx, env, 2*time.Minute, "ShrinkNotSupported")
				Expect(shrink.Message).NotTo(BeEmpty())
				Expect(env.Update(ctx, func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.SystemDisk.Size = sysSize.DeepCopy()
				})).To(Succeed())
				waitAcceptedTrue(ctx, env, 2*time.Minute)

				// An offline grow of both disks is accepted and applied.
				Expect(env.Update(ctx, func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.SystemDisk.Size = growSys.DeepCopy()
					e.Spec.DataDisks[0].Size = qty(growData.String())
				})).To(Succeed())
				waitAcceptedTrue(ctx, env, 2*time.Minute)
				_, startErr := env.Start(ctx)
				Expect(startErr).NotTo(HaveOccurred(), "starting after the offline resize")
				Expect(env.WaitReady(ctx)).To(Succeed(), "status after offline resize: %s", env.Summary())

				guestWaitMount(ctx, sess, "/data", 2*time.Minute)
				Expect(guestReadMarker(ctx, sess, "/data/vm19-marker")).To(Equal(marker),
					"data marker did not survive the offline resize")

				rootOut := strings.TrimSpace(guestRunOK(ctx, sess, "df -B1 --output=size / | tail -n 1 | tr -d ' '"))
				rootBytes, err := strconv.ParseInt(rootOut, 10, 64)
				Expect(err).NotTo(HaveOccurred(), "parsing df output %q", rootOut)
				Expect(rootBytes).To(BeNumerically(">=", growSys.Value()-(128<<20)),
					"guest root filesystem (%d bytes) did not grow to the requested system disk (%d bytes)",
					rootBytes, growSys.Value())

				devOut := strings.TrimSpace(guestRunOK(ctx, sess, "findmnt -no SOURCE /data"))
				devSizeOut := strings.TrimSpace(guestRunOK(ctx, sess, "sudo blockdev --getsize64 "+devOut))
				dataBytes, err := strconv.ParseInt(devSizeOut, 10, 64)
				Expect(err).NotTo(HaveOccurred(), "parsing blockdev output %q for %s", devSizeOut, devOut)
				Expect(dataBytes).To(BeNumerically(">=", growData.Value()),
					"guest data block device (%d bytes) did not grow to the requested data disk (%d bytes)",
					dataBytes, growData.Value())

				rootPVC, err := env.PVC(ctx, env.Name+"-rootdisk")
				Expect(err).NotTo(HaveOccurred())
				Expect(rootPVC).NotTo(BeNil())
				rootGot := rootPVC.Spec.Resources.Requests[corev1.ResourceStorage]
				Expect(rootGot.Cmp(growSys)).To(Equal(0))
				dataPVC, err := env.PVC(ctx, env.Name+"-data-vol")
				Expect(err).NotTo(HaveOccurred())
				Expect(dataPVC).NotTo(BeNil())
				dataGot := dataPVC.Spec.Resources.Requests[corev1.ResourceStorage]
				Expect(dataGot.Cmp(growData)).To(Equal(0))

				acceptance.Evidence.Pass(19, "offline resize visible in guest", acceptanceCommand(19),
					fmt.Sprintf("system %s->%s (guest root=%d bytes) data %s->%s (guest blockdev=%d bytes); "+
						"online rejection:%s/%s; shrink rejection:%s/%s; marker=%s",
						sysSize.String(), growSys.String(), rootBytes,
						dataSize.String(), growData.String(), dataBytes,
						online.Reason, online.Message, shrink.Reason, shrink.Message, marker))
			})
		})

	Describe("item 20: application ports are published and invalid ones refused",
		Label(vmacceptance.LabelItem(20)), func() {

			It("rejects a port name reserved by the platform", func(ctx SpecContext) {
				requireAcceptance()
				env := createAcceptanceEnv(ctx, "vm20-conflict", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.Ports = []aiv1alpha1.PortSpec{{
						Name:          "ssh",
						Type:          aiv1alpha1.PortTypeTCP,
						ContainerPort: 2222,
					}}
				})
				cond := waitAcceptedFalseReason(ctx, env, 2*time.Minute, "PortCollision")
				Expect(cond.Message).NotTo(BeEmpty())
				Expect(env.Refresh(ctx)).To(Succeed())
				Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseFailed))
				Expect(env.Object().Status.Phase.Reason).To(Equal("PortCollision"))
				Expect(env.Object().Status.Conditions).NotTo(BeEmpty())
				vmObj, err := env.VM(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(vmObj).To(BeNil(), "a refused environment must not render a VirtualMachine")

				acceptance.Evidence.Pass(20, "reserved port name rejected pre-create", acceptanceCommand(20),
					fmt.Sprintf("port name ssh -> Accepted=False/%s message=%q phase=Failed/%s no VM rendered",
						cond.Reason, cond.Message, env.Object().Status.Phase.Reason))
			})

			It("rejects an invalid port name before the guest starts", func(ctx SpecContext) {
				requireAcceptance()
				env := createAcceptanceEnv(ctx, "vm20-badname", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.Ports = []aiv1alpha1.PortSpec{{
						Name:          "Bad_Name",
						Type:          aiv1alpha1.PortTypeHTTP,
						ContainerPort: 8080,
					}}
				})
				cond := waitAcceptedFalseReason(ctx, env, 2*time.Minute, "PortNameInvalid")
				Expect(cond.Message).NotTo(BeEmpty())
				Expect(env.Refresh(ctx)).To(Succeed())
				Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseFailed))
				Expect(env.Object().Status.Conditions).NotTo(BeEmpty())
				vmObj, err := env.VM(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(vmObj).To(BeNil(), "a refused environment must not render a VirtualMachine")

				acceptance.Evidence.Pass(20, "invalid port name rejected pre-create", acceptanceCommand(20),
					fmt.Sprintf("port name Bad_Name -> Accepted=False/%s message=%q no VM rendered",
						cond.Reason, cond.Message))
			})

			It("rejects an unsupported port type at admission", func(ctx SpecContext) {
				requireAcceptance()
				obj := acceptance.Manifest("vm20-badtype", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.Ports = []aiv1alpha1.PortSpec{{
						Name:          "badtype",
						Type:          aiv1alpha1.PortType("sctp"),
						ContainerPort: 8080,
					}}
				})
				err := acceptance.Client.Create(ctx, obj)
				Expect(err).To(HaveOccurred(), "an unsupported port type must be refused by the API server")
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got %v", err)
				Expect(err.Error()).To(ContainSubstring("sctp"))

				acceptance.Evidence.Pass(20, "unsupported port type rejected at admission", acceptanceCommand(20),
					fmt.Sprintf("port type sctp -> API server rejected: %s", err.Error()))
			})

			It("reaches HTTP and TCP application ports and a UDP port when directly routable", func(ctx SpecContext) {
				requireAcceptance()
				env := createAcceptanceEnv(ctx, "vm20-app", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.Ports = []aiv1alpha1.PortSpec{
						{Name: "web", Type: aiv1alpha1.PortTypeHTTP, ContainerPort: 8080},
						{Name: "app-tcp", Type: aiv1alpha1.PortTypeTCP, ContainerPort: 9000},
						{Name: "app-udp", Type: aiv1alpha1.PortTypeUDP, ContainerPort: 9001},
					}
				})
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())

				sess := openAcceptanceSSH(ctx, env)
				requireGuestPython(ctx, sess)
				startPortServer(ctx, sess)

				web, ok := env.Endpoint("web")
				Expect(ok).To(BeTrue(), "web endpoint missing; have %v", env.EndpointNames())
				Expect(web.Address).To(HavePrefix("http://"))

				probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				status, body, err := httpGet(probeCtx, web.Address)
				Expect(err).NotTo(HaveOccurred(), "fetching %s", web.Address)
				Expect(status).To(Equal(http.StatusOK))
				Expect(body).To(ContainSubstring("cubestack-port-check"))

				tcpEP, ok := env.Endpoint("app-tcp")
				Expect(ok).To(BeTrue(), "app-tcp endpoint missing; have %v", env.EndpointNames())
				var tcpGot string
				for attempt := 1; attempt <= 3; attempt++ {
					echoCtx, echoCancel := context.WithTimeout(ctx, 20*time.Second)
					tcpGot, err = tcpEcho(echoCtx, tcpEP.Address, "cubestack-tcp-echo")
					echoCancel()
					if err == nil && tcpGot == "cubestack-tcp-echo" {
						break
					}
					time.Sleep(2 * time.Second)
				}
				Expect(err).NotTo(HaveOccurred(), "TCP echo through %s", tcpEP.Address)
				Expect(tcpGot).To(Equal("cubestack-tcp-echo"))

				acceptance.Evidence.Pass(20, "HTTP and TCP app ports reachable", acceptanceCommand(20),
					fmt.Sprintf("web=%s -> 200 %q; app-tcp=%s -> echoed %q",
						web.Address, strings.TrimSpace(body), tcpEP.Address, tcpGot))

				udpEP, ok := env.Endpoint("app-udp")
				Expect(ok).To(BeTrue(), "app-udp endpoint missing; have %v", env.EndpointNames())
				if acceptance.Dialer.Proxy != "" {
					acceptance.Evidence.Skip(20, "UDP app port reachable",
						"VM_E2E_PROXY only forwards TCP; run from a host with a direct route to the Gateway for UDP")
					return
				}
				var udpGot string
				for attempt := 1; attempt <= 3; attempt++ {
					echoCtx, echoCancel := context.WithTimeout(ctx, 20*time.Second)
					udpGot, err = udpEcho(echoCtx, udpEP.Address, "cubestack-udp-echo")
					echoCancel()
					if err == nil && udpGot == "cubestack-udp-echo" {
						break
					}
					time.Sleep(2 * time.Second)
				}
				Expect(err).NotTo(HaveOccurred(), "UDP echo through %s", udpEP.Address)
				Expect(udpGot).To(Equal("cubestack-udp-echo"))
				acceptance.Evidence.Pass(20, "UDP app port reachable", acceptanceCommand(20),
					fmt.Sprintf("app-udp=%s -> echoed %q", udpEP.Address, udpGot))
			})
		})
})
