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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/test/e2e/vmacceptance"
)

var nadGVK = schema.GroupVersionKind{Group: "k8s.cni.cncf.io", Version: "v1", Kind: "NetworkAttachmentDefinition"}

func waitIPClaimCondition(
	ctx context.Context, name string, timeout time.Duration,
	want metav1.ConditionStatus, reasons ...string,
) *ipamv1alpha1.IPClaim {
	requireAcceptance()
	deadline := time.Now().Add(timeout)
	var last ipamv1alpha1.IPClaim
	for {
		err := acceptance.Client.Get(ctx,
			types.NamespacedName{Namespace: acceptance.Namespace, Name: name}, &last)
		if err == nil {
			cond := apimeta.FindStatusCondition(last.Status.Conditions, ipamv1alpha1.ConditionReady)
			if cond != nil && cond.Status == want {
				if len(reasons) == 0 {
					return &last
				}
				for _, r := range reasons {
					if cond.Reason == r {
						return &last
					}
				}
			}
		}
		if time.Now().After(deadline) {
			cond := apimeta.FindStatusCondition(last.Status.Conditions, ipamv1alpha1.ConditionReady)
			var got string
			if cond != nil {
				got = fmt.Sprintf("%s/%s (%s)", cond.Status, cond.Reason, cond.Message)
			}
			ExpectWithOffset(2, false, "IPClaim %s did not reach Ready=%s/%v within %s; last=%s assignedIP=%q",
				name, want, reasons, timeout, got, last.Status.AssignedIP)
		}
		select {
		case <-ctx.Done():
			ExpectWithOffset(2, ctx.Err()).NotTo(HaveOccurred())
		case <-time.After(time.Second):
		}
	}
}

func deleteIPClaim(ctx context.Context, name string) {
	claim := &ipamv1alpha1.IPClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: acceptance.Namespace}}
	_ = client.IgnoreNotFound(acceptance.Client.Delete(ctx, claim))
	deadline := time.Now().Add(2 * time.Minute)
	for {
		err := acceptance.Client.Get(ctx,
			types.NamespacedName{Namespace: acceptance.Namespace, Name: name}, claim)
		if err != nil && strings.Contains(err.Error(), "not found") {
			return
		}
		if time.Now().After(deadline) {
			ExpectWithOffset(2, false, "IPClaim %s did not go away after delete (last error %v)", name, err)
		}
		select {
		case <-ctx.Done():
			ExpectWithOffset(2, ctx.Err()).NotTo(HaveOccurred())
		case <-time.After(time.Second):
		}
	}
}

func parseGuestKV(output string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if ok {
			out[k] = v
		}
	}
	return out
}

var _ = Describe("VM acceptance device and storage items", Label(vmacceptance.LabelAcceptance), Serial, func() {

	Describe("item 7: MetaX GPU passthrough",
		Label(vmacceptance.LabelItem(7), vmacceptance.LabelGPU), func() {

			It("shows the passed-through MXC500 in the guest and keeps the card exclusive", func(ctx SpecContext) {
				requireAcceptance()
				if acceptance.Cluster.GPUCapacity < 1 {
					acceptance.Evidence.Skip(7, "GPU passthrough",
						fmt.Sprintf("no node advertises metax-tech.com/vfio-gpu (GPUCapacity=%d)", acceptance.Cluster.GPUCapacity))
					Skip("no node advertises metax-tech.com/vfio-gpu; item 7 needs a MetaX GPU passthrough node")
				}
				image := acceptance.ImageName
				if acceptance.GPUImage != "" {
					image = acceptance.GPUImage
				}
				diskSize := systemDiskForImage(ctx, image)
				mutateGPU := func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.Image = image
					e.Spec.SystemDisk.Size = diskSize
					e.Spec.Resources.GPU = &aiv1alpha1.GPUSpec{
						Vendor: aiv1alpha1.AcceleratorVendorMetax,
						Count:  ptrInt32(1),
					}
				}
				env := createAcceptanceEnv(ctx, "vm07-gpu", mutateGPU)
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())

				vmi, err := env.VMI(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(vmi).NotTo(BeNil())
				hostDevices, found, err := unstructured.NestedSlice(vmi.Object,
					"spec", "domain", "devices", "hostDevices")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue(), "VMI spec.domain.devices.hostDevices is absent")
				Expect(hostDevices).To(HaveLen(1),
					"one GPU request must render exactly one hostDevice: %v", hostDevices)
				deviceName, _, _ := unstructured.NestedString(hostDevices[0].(map[string]any), "deviceName")
				Expect(deviceName).To(Equal("metax-tech.com/vfio-gpu"))

				pods, err := env.LauncherPods(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(pods).To(HaveLen(1))
				requested, ok := launcherResourceQuantity(&pods[0], "metax-tech.com/vfio-gpu")
				Expect(ok).To(BeTrue(), "launcher pod does not request metax-tech.com/vfio-gpu")
				Expect(requested.Cmp(resource.MustParse("1"))).To(Equal(0),
					"launcher pod requests %s cards, want 1 (cards are never shared)", requested.String())

				sess := openAcceptanceSSH(ctx, env)
				pciRes := guestRunTimeout(ctx, 60*time.Second, sess, "lspci -nn")
				if pciRes.ExitCode == 127 {
					ExpectWithOffset(1, false,
						"lspci is not installed in the guest; VM_E2E_GPU_IMAGE must include pciutils, the MACA driver and mx-smi")
				}
				ExpectWithOffset(1, pciRes.ExitCode).To(Equal(0), "lspci failed: %s", pciRes.Stderr)
				var matchedLines []string
				for _, line := range strings.Split(pciRes.Stdout, "\n") {
					if strings.Contains(strings.ToLower(line), "9999:4001") {
						matchedLines = append(matchedLines, strings.TrimSpace(line))
					}
				}
				Expect(matchedLines).To(HaveLen(1),
					"lspci -nn must show exactly one MetaX MXC500 (9999:4001); output:\n%s", pciRes.Stdout)

				mx := guestRunTimeout(ctx, 2*time.Minute, sess, "mx-smi")
				if mx.ExitCode != 0 {
					mx = guestRunTimeout(ctx, 2*time.Minute, sess, "sudo mx-smi")
				}
				ExpectWithOffset(1, mx.ExitCode).To(Equal(0),
					"mx-smi failed in the guest (exit %d): %s; VM_E2E_GPU_IMAGE must include the MACA driver "+
						"(see README item 7 fixture)", mx.ExitCode, strings.TrimSpace(mx.Stderr))
				mxOut := strings.TrimSpace(mx.Stdout)
				ExpectWithOffset(1, mxOut).NotTo(BeEmpty(), "mx-smi printed nothing")

				exclusivity := "capacity>1; one hostDevice and one vfio-gpu request per environment"
				if acceptance.Cluster.GPUCapacity == 1 {
					exclEnv := createAcceptanceEnv(ctx, "vm07-gpu-excl", mutateGPU)
					err := exclEnv.WaitUntil(ctx, 3*time.Minute, "Pending with InsufficientGpu", func(e *aiv1alpha1.VMEnvironment) bool {
						if e.Status.Phase == nil || e.Status.Phase.Name != aiv1alpha1.VMPhasePending {
							return false
						}
						c := apimeta.FindStatusCondition(e.Status.Conditions, string(aiv1alpha1.ConditionPlatformReady))
						return c != nil && c.Status == metav1.ConditionFalse && c.Reason == "InsufficientGpu" &&
							c.Message != "" && e.Status.Phase.Reason != "" && e.Status.Phase.Message != ""
					})
					Expect(err).NotTo(HaveOccurred(),
						"a second GPU environment must not start while the only card is held; status: %s", exclEnv.Summary())
					exclVMI, err := exclEnv.VMI(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(exclVMI).To(BeNil(), "a GPU environment waiting for a card must not render a VMI")
					exclusivity = fmt.Sprintf("capacity=1; second environment Pending/%s without a VMI",
						exclEnv.Object().Status.Phase.Reason)
				}

				acceptance.Evidence.Pass(7, "GPU passthrough visible and exclusive", acceptanceCommand(7),
					fmt.Sprintf("image=%s GPUCapacity=%d lspci=%q hostDevices=1 deviceName=%s message=%q; %s",
						image, acceptance.Cluster.GPUCapacity, matchedLines[0], deviceName, deviceName, exclusivity))
			})
		})

	Describe("item 8: RoCE VF and ib_write_bw between two guests",
		Label(vmacceptance.LabelItem(8), vmacceptance.LabelRDMA), func() {

			It("shows PORT_ACTIVE on both guests and prints ib_write_bw bandwidth", func(ctx SpecContext) {
				requireAcceptance()
				pool := acceptance.RoCEPool
				if pool == "" {
					pool = acceptance.Cluster.RoCEPool
				}
				if pool == "" {
					acceptance.Evidence.Skip(8, "RoCE ib_write_bw",
						"no IPPool labelled ai.cubestack.io/roce-pool=true admits this run namespace; set VM_E2E_RDMA_POOL")
					Skip("no RoCE IPPool fixture; set VM_E2E_RDMA_POOL to a pool that admits the run namespace")
				}
				if acceptance.Cluster.RoCECapacity < 2 {
					acceptance.Evidence.Skip(8, "RoCE ib_write_bw",
						fmt.Sprintf("RoCECapacity=%d is below 2; two RDMA environments need two VFs", acceptance.Cluster.RoCECapacity))
					Skip(fmt.Sprintf("cluster advertises %d %s resources, need at least 2 for two RDMA guests",
						acceptance.Cluster.RoCECapacity, acceptance.Cluster.RoCEResource))
				}

				diskSize := acceptance.SystemDiskSize()
				mutateRoCE := func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.SystemDisk.Size = diskSize
					e.Spec.Network = &aiv1alpha1.VMNetworkSpec{
						RDMAEnabled: true,
						RDMAType:    aiv1alpha1.RDMATypeRoCE,
					}
				}
				envA := createAcceptanceEnv(ctx, "vm08-roce-a", mutateRoCE)
				Expect(envA.WaitReady(ctx)).To(Succeed(), "status A: %s", envA.Summary())
				envB := createAcceptanceEnv(ctx, "vm08-roce-b", mutateRoCE)
				Expect(envB.WaitReady(ctx)).To(Succeed(), "status B: %s", envB.Summary())

				sessA := openAcceptanceSSH(ctx, envA)
				sessB := openAcceptanceSSH(ctx, envB)

				for label, sess := range map[string]*vmacceptance.Session{"a": sessA, "b": sessB} {
					devinfo := guestRunTimeout(ctx, 60*time.Second, sess, "ibv_devinfo -v")
					if devinfo.ExitCode == 127 {
						ExpectWithOffset(1, false,
							"ibv_devinfo is not installed in guest %s; the VM image must include rdma-core and perftest", label)
					}
					ExpectWithOffset(1, devinfo.ExitCode).To(Equal(0),
						"ibv_devinfo failed on guest %s: %s", label, devinfo.Stderr)
					ExpectWithOffset(1, devinfo.Stdout).To(ContainSubstring("PORT_ACTIVE"),
						"guest %s ibv_devinfo does not report PORT_ACTIVE:\n%s", label, devinfo.Stdout)
				}

				discover := `d=$(ls /sys/class/infiniband | head -n1)
[ -n "$d" ] || { echo "no-ibdev"; exit 2; }
for n in /sys/class/infiniband/$d/device/net/*; do
  nd=$(basename "$n")
  ip=$(ip -4 -o addr show dev "$nd" 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n1)
  if [ -n "$ip" ]; then echo "dev=$d net=$nd ip=$ip"; exit 0; fi
done
echo "dev=$d net=none ip=none"; exit 3`
				findGID := `d=$1
for f in /sys/class/infiniband/$d/ports/1/gid_attrs/types/*; do
  [ -f "$f" ] || continue
  i=$(basename "$f")
  if [ "$(cat "$f")" = "RoCE v2" ]; then
    g=$(cat /sys/class/infiniband/$d/ports/1/gids/$i 2>/dev/null || echo "")
    if [ -n "$g" ] && [ "$g" != "0000:0000:0000:0000:0000:0000:0000:0000" ]; then echo "$i"; exit 0; fi
  fi
done
exit 4`

				infoA := parseGuestKV(guestRunOK(ctx, sessA, discover))
				infoB := parseGuestKV(guestRunOK(ctx, sessB, discover))
				Expect(infoA["dev"]).NotTo(BeEmpty(), "guest A has no RDMA device")
				Expect(infoB["dev"]).NotTo(BeEmpty(), "guest B has no RDMA device")
				Expect(infoA["ip"]).NotTo(BeEmpty(), "guest A has no IPv4 on its RoCE interface")
				Expect(infoB["ip"]).NotTo(BeEmpty(), "guest B has no IPv4 on its RoCE interface")

				gidARes := guestRunTimeout(ctx, 30*time.Second, sessA, fmt.Sprintf(findGID, infoA["dev"]))
				gidBRes := guestRunTimeout(ctx, 30*time.Second, sessB, fmt.Sprintf(findGID, infoB["dev"]))
				ExpectWithOffset(1, gidARes.ExitCode).To(Equal(0),
					"guest A has no non-zero RoCE v2 GID; ibv_devinfo:\n%s",
					guestRunOK(ctx, sessA, "ibv_devinfo -v | head -60"))
				ExpectWithOffset(1, gidBRes.ExitCode).To(Equal(0),
					"guest B has no non-zero RoCE v2 GID; ibv_devinfo:\n%s",
					guestRunOK(ctx, sessB, "ibv_devinfo -v | head -60"))
				gidA := strings.TrimSpace(gidARes.Stdout)
				gidB := strings.TrimSpace(gidBRes.Stdout)

				serverCmd := fmt.Sprintf(
					"nohup sudo ib_write_bw -d %s -x %s -p 18515 --report_gbits </dev/null >/tmp/ib_write_bw.log 2>&1 & echo started",
					infoB["dev"], gidB)
				guestRunOK(ctx, sessB, serverCmd)
				// Wait for the server process to exist before connecting.
				deadline := time.Now().Add(30 * time.Second)
				for {
					res := guestRunTimeout(ctx, 15*time.Second, sessB, "pgrep -f 'ib_write_bw -d' >/dev/null")
					if res.ExitCode == 0 {
						break
					}
					if time.Now().After(deadline) {
						logOut := guestRunOK(ctx, sessB, "sudo cat /tmp/ib_write_bw.log 2>/dev/null || true")
						ExpectWithOffset(1, false, "ib_write_bw server did not start on guest B; log: %s", logOut)
					}
					time.Sleep(500 * time.Millisecond)
				}

				clientCmd := fmt.Sprintf(
					"sudo ib_write_bw -d %s -x %s -p 18515 --report_gbits %s",
					infoA["dev"], gidA, infoB["ip"])
				bwRes := guestRunTimeout(ctx, 3*time.Minute, sessA, clientCmd)
				serverLog := guestRunOK(ctx, sessB, "sudo cat /tmp/ib_write_bw.log 2>/dev/null || true")
				ExpectWithOffset(1, bwRes.ExitCode).To(Equal(0),
					"ib_write_bw client failed (exit %d): stdout=%s stderr=%s serverLog=%s",
					bwRes.ExitCode, bwRes.Stdout, bwRes.Stderr, serverLog)
				ExpectWithOffset(1, bwRes.Stdout).To(ContainSubstring("BW average"),
					"ib_write_bw output did not report a bandwidth average:\n%s", bwRes.Stdout)
				ExpectWithOffset(1, bwRes.Stdout).To(ContainSubstring("Gb/sec"),
					"ib_write_bw output is not in Gb/sec:\n%s", bwRes.Stdout)
				header, data := bwSummaryLines(bwRes.Stdout)
				ExpectWithOffset(1, data).NotTo(BeEmpty(), "no bandwidth measurement row in:\n%s", bwRes.Stdout)

				acceptance.Evidence.Pass(8, "RoCE ib_write_bw", acceptanceCommand(8),
					fmt.Sprintf("pool=%s A=%s/%s B=%s/%s state=PORT_ACTIVE; %s | %s",
						pool, infoA["net"], infoA["ip"], infoB["net"], infoB["ip"],
						strings.TrimSpace(header), strings.TrimSpace(data)))
			})
		})

	Describe("item 9: fixed underlay addresses are freed and duplicates rejected",
		Label(vmacceptance.LabelItem(9), vmacceptance.LabelUnderlay), func() {

			It("rejects a duplicate address while held and frees it on deletion", func(ctx SpecContext) {
				requireAcceptance()
				if acceptance.UnderlayPool == "" {
					acceptance.Evidence.Skip(9, "underlay address lifecycle", "VM_E2E_UNDERLAY_POOL is not set")
					Skip("VM_E2E_UNDERLAY_POOL is not set; item 9 needs an IPPool that admits this run namespace")
				}
				var pool ipamv1alpha1.IPPool
				Expect(acceptance.Client.Get(ctx, client.ObjectKey{Name: acceptance.UnderlayPool}, &pool)).
					To(Succeed(), "reading IPPool %q", acceptance.UnderlayPool)
				allowExact := pool.Spec.AllowExact == nil || *pool.Spec.AllowExact

				env := createAcceptanceEnv(ctx, "vm09-ip", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.Network = &aiv1alpha1.VMNetworkSpec{
						Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: acceptance.UnderlayPool},
					}
				})
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
				ip := env.Object().Status.IP
				Expect(ip).NotTo(BeEmpty(), "status.ip is empty for an underlay environment")

				claimName := env.Name + "-ip"
				claim, err := env.IPClaim(ctx, claimName)
				Expect(err).NotTo(HaveOccurred())
				Expect(claim).NotTo(BeNil())
				Expect(claim.Status.AssignedIP).To(Equal(ip))
				nadName := env.Name + "-static"
				nad, err := env.GetUnstructured(ctx, nadGVK, env.Namespace, nadName)
				Expect(err).NotTo(HaveOccurred())
				Expect(nad).NotTo(BeNil(), "NAD %s is missing", nadName)

				// A duplicate Exact request for the held address must be refused.
				dupName := env.Name + "-dup"
				dup := &ipamv1alpha1.IPClaim{
					ObjectMeta: metav1.ObjectMeta{Name: dupName, Namespace: env.Namespace},
					Spec: ipamv1alpha1.IPClaimSpec{
						PoolRef: acceptance.UnderlayPool,
						Allocation: &ipamv1alpha1.AddressAllocation{
							Strategy: ipamv1alpha1.AllocationExact,
							Address:  ip,
						},
					},
				}
				Expect(acceptance.Client.Create(ctx, dup)).To(Succeed())
				DeferCleanup(func() {
					cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
					defer cancel()
					_ = acceptance.Client.Delete(cleanupCtx, dup)
				})
				wantReason := "AddressUnavailable"
				if !allowExact {
					wantReason = "ExactNotAllowed"
				}
				dupClaim := waitIPClaimCondition(ctx, dupName, 2*time.Minute, metav1.ConditionFalse, wantReason)
				dupCond := apimeta.FindStatusCondition(dupClaim.Status.Conditions, ipamv1alpha1.ConditionReady)
				Expect(dupCond).NotTo(BeNil())
				Expect(dupCond.Message).NotTo(BeEmpty())
				Expect(dupClaim.Status.AssignedIP).To(BeEmpty(),
					"a rejected exact claim must not receive the held address")
				deleteIPClaim(ctx, dupName)

				// Deleting the environment removes its claim, NAD and access surface.
				Expect(env.Delete(ctx)).To(Succeed())
				Expect(env.WaitGone(ctx, 10*time.Minute)).To(Succeed())
				derived, err := env.WaitNoDerived(ctx, 5*time.Minute)
				Expect(err).NotTo(HaveOccurred())
				Expect(derived).To(BeEmpty(), "derived objects remain after deletion: %s",
					vmacceptance.SummaryDerived(derived))
				goneClaim, err := env.IPClaim(ctx, claimName)
				Expect(err).NotTo(HaveOccurred())
				Expect(goneClaim).To(BeNil(), "IPClaim %s still exists after deletion", claimName)
				goneNAD, err := env.GetUnstructured(ctx, nadGVK, env.Namespace, nadName)
				Expect(err).NotTo(HaveOccurred())
				Expect(goneNAD).To(BeNil(), "NAD %s still exists after deletion", nadName)
				consoleRoute, err := env.ConsoleRoute(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(consoleRoute).To(BeNil(), "console HTTPRoute still exists after deletion")

				// The freed address can be allocated again.
				reuseDetail := ""
				if allowExact {
					reuseName := env.Name + "-reuse"
					reuse := &ipamv1alpha1.IPClaim{
						ObjectMeta: metav1.ObjectMeta{Name: reuseName, Namespace: env.Namespace},
						Spec: ipamv1alpha1.IPClaimSpec{
							PoolRef: acceptance.UnderlayPool,
							Allocation: &ipamv1alpha1.AddressAllocation{
								Strategy: ipamv1alpha1.AllocationExact,
								Address:  ip,
							},
						},
					}
					Expect(acceptance.Client.Create(ctx, reuse)).To(Succeed())
					got := waitIPClaimCondition(ctx, reuseName, 2*time.Minute, metav1.ConditionTrue)
					Expect(got.Status.AssignedIP).To(Equal(ip), "the freed address was not assignable again")
					deleteIPClaim(ctx, reuseName)
					reuseDetail = "exact reuse claim Ready with the same address"
				} else {
					replacement := createAcceptanceEnv(ctx, env.Name+"-reuse", func(e *aiv1alpha1.VMEnvironment) {
						e.Spec.Network = &aiv1alpha1.VMNetworkSpec{
							Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: acceptance.UnderlayPool},
						}
					})
					Expect(replacement.WaitReady(ctx)).To(Succeed(), "replacement status: %s", replacement.Summary())
					Expect(replacement.Object().Status.IP).NotTo(BeEmpty())
					reuseDetail = "replacement environment Ready with address " + replacement.Object().Status.IP
				}

				acceptance.Evidence.Pass(9, "underlay address lifecycle", acceptanceCommand(9),
					fmt.Sprintf("pool=%s allowExact=%t ip=%s claim=%s NAD=%s; duplicate=%s/%q; deleted: claim/NAD/route gone, derived empty; %s",
						acceptance.UnderlayPool, allowExact, ip, claimName, nadName,
						dupCond.Reason, dupCond.Message, reuseDetail))
			})
		})

	Describe("item 11: data disks mount and persist across stop/start",
		Label(vmacceptance.LabelItem(11)), func() {

			It("mounts an owned block data disk and keeps its data across stop/start", func(ctx SpecContext) {
				requireAcceptance()
				env := createAcceptanceEnv(ctx, "vm11-block", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{
						Name:      "store",
						Type:      aiv1alpha1.VMDataDiskBlock,
						Size:      qty("5Gi"),
						MountPath: "/data",
					}}
				})
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
				sess := openAcceptanceSSH(ctx, env)
				guestWaitMount(ctx, sess, "/data", 2*time.Minute)
				marker := "block-data-ok"
				guestWriteMarker(ctx, sess, "/data/vm11-marker", marker)
				Expect(guestReadMarker(ctx, sess, "/data/vm11-marker")).To(Equal(marker))

				claimName := env.Name + "-data-store"
				pvc, err := env.PVC(ctx, claimName)
				Expect(err).NotTo(HaveOccurred())
				Expect(pvc).NotTo(BeNil(), "data disk PVC %s is missing", claimName)
				Expect(pvc.Status.Phase).To(Equal(corev1.ClaimBound))
				Expect(pvc.Spec.VolumeMode).NotTo(BeNil())
				Expect(*pvc.Spec.VolumeMode).To(Equal(corev1.PersistentVolumeBlock))

				Expect(env.Stop(ctx)).To(Succeed())
				Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseStopped))
				Expect(env.SetRunning(ctx, true)).To(Succeed())
				Expect(env.WaitReady(ctx)).To(Succeed(), "status after restart: %s", env.Summary())
				guestWaitMount(ctx, sess, "/data", 2*time.Minute)
				Expect(guestReadMarker(ctx, sess, "/data/vm11-marker")).To(Equal(marker),
					"block data disk content did not survive stop/start")

				dataDiskStatus := diskStatusByName(env, "store")
				Expect(dataDiskStatus).NotTo(BeNil(), "status.dataDisks has no entry for store")
				Expect(dataDiskStatus.PVCName).To(Equal(claimName))

				acceptance.Evidence.Pass(11, "owned block data disk persists", acceptanceCommand(11),
					fmt.Sprintf("disk=store pvc=%s phase=Bound mode=Block mount=/data marker=%s persisted=true",
						claimName, marker))
			})

			It("mounts a shared RWX filesystem disk and keeps its data across stop/start", func(ctx SpecContext) {
				requireAcceptance()
				if acceptance.SharedPVC == "" {
					acceptance.Evidence.Skip(11, "shared RWX data disk persists",
						"VM_E2E_SHARED_PVC is not set")
					Skip("VM_E2E_SHARED_PVC is not set; create an RWX Filesystem PVC in the run namespace " +
						"and point VM_E2E_SHARED_PVC at it")
				}
				var shared corev1.PersistentVolumeClaim
				Expect(acceptance.Client.Get(ctx,
					types.NamespacedName{Namespace: acceptance.Namespace, Name: acceptance.SharedPVC}, &shared)).
					To(Succeed(), "reading shared PVC %s/%s", acceptance.Namespace, acceptance.SharedPVC)
				Expect(shared.Status.Phase).To(Equal(corev1.ClaimBound),
					"shared PVC %s/%s is %s, need Bound", acceptance.Namespace, shared.Name, shared.Status.Phase)

				env := createAcceptanceEnv(ctx, "vm11-shared", func(e *aiv1alpha1.VMEnvironment) {
					e.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{
						Name:      "shared",
						Type:      aiv1alpha1.VMDataDiskShared,
						PVCName:   acceptance.SharedPVC,
						MountPath: "/shared",
					}}
				})
				Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
				sess := openAcceptanceSSH(ctx, env)
				guestWaitMount(ctx, sess, "/shared", 2*time.Minute)
				marker := "shared-data-ok"
				guestWriteMarker(ctx, sess, "/shared/vm11-shared-marker", marker)
				Expect(guestReadMarker(ctx, sess, "/shared/vm11-shared-marker")).To(Equal(marker))

				Expect(env.Stop(ctx)).To(Succeed())
				Expect(env.Phase()).To(Equal(aiv1alpha1.VMPhaseStopped))
				Expect(env.SetRunning(ctx, true)).To(Succeed())
				Expect(env.WaitReady(ctx)).To(Succeed(), "status after restart: %s", env.Summary())
				guestWaitMount(ctx, sess, "/shared", 2*time.Minute)
				Expect(guestReadMarker(ctx, sess, "/shared/vm11-shared-marker")).To(Equal(marker),
					"shared filesystem data did not survive stop/start")

				var after corev1.PersistentVolumeClaim
				Expect(acceptance.Client.Get(ctx,
					types.NamespacedName{Namespace: acceptance.Namespace, Name: acceptance.SharedPVC}, &after)).
					To(Succeed())
				Expect(after.UID).To(Equal(shared.UID), "the shared PVC was replaced across stop/start")
				dataDiskStatus := diskStatusByName(env, "shared")
				Expect(dataDiskStatus).NotTo(BeNil())
				Expect(dataDiskStatus.PVCName).To(Equal(acceptance.SharedPVC))

				acceptance.Evidence.Pass(11, "shared RWX data disk persists", acceptanceCommand(11),
					fmt.Sprintf("pvc=%s uid=%s mount=/shared marker=%s persisted=true",
						acceptance.SharedPVC, shared.UID, marker))
			})
		})

	Describe("item 12: deletion follows the disk retention policy",
		Label(vmacceptance.LabelItem(12)), func() {

			It("stops first, deletes owned disks, retains flagged disks, keeps shared volumes and leaves no orphans",
				func(ctx SpecContext) {
					requireAcceptance()
					sharedConfigured := acceptance.SharedPVC != ""
					var sharedBefore corev1.PersistentVolumeClaim
					if sharedConfigured {
						Expect(acceptance.Client.Get(ctx,
							types.NamespacedName{Namespace: acceptance.Namespace, Name: acceptance.SharedPVC},
							&sharedBefore)).To(Succeed(), "reading shared PVC %s/%s",
							acceptance.Namespace, acceptance.SharedPVC)
						Expect(sharedBefore.Status.Phase).To(Equal(corev1.ClaimBound))
					}

					mutate := func(e *aiv1alpha1.VMEnvironment) {
						e.Spec.SystemDisk.Retain = true
						e.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
							{Name: "gone", Type: aiv1alpha1.VMDataDiskBlock, Size: qty("2Gi")},
							{Name: "keep", Type: aiv1alpha1.VMDataDiskBlock, Size: qty("2Gi"),
								MountPath: "/keep", Retain: true},
						}
						if sharedConfigured {
							e.Spec.DataDisks = append(e.Spec.DataDisks, aiv1alpha1.VMDataDisk{
								Name: "shared", Type: aiv1alpha1.VMDataDiskShared,
								PVCName: acceptance.SharedPVC, MountPath: "/shared",
							})
						}
					}
					env := createAcceptanceEnv(ctx, "vm12-del", mutate)
					Expect(env.WaitReady(ctx)).To(Succeed(), "status: %s", env.Summary())
					sess := openAcceptanceSSH(ctx, env)
					guestWaitMount(ctx, sess, "/keep", 2*time.Minute)
					rootMarker := "retained-root-ok"
					keepMarker := "retained-keep-ok"
					guestWriteMarker(ctx, sess, "/root/vm12-root-marker", rootMarker)
					guestWriteMarker(ctx, sess, "/keep/vm12-keep-marker", keepMarker)

					envUID := env.Object().UID
					rootName := env.Name + "-rootdisk"
					keepName := env.Name + "-data-keep"
					goneName := env.Name + "-data-gone"

					// The guest must stop before the disks are deleted. Poll for both
					// disappearances and compare when each was first seen gone.
					Expect(env.Delete(ctx)).To(Succeed())
					var vmiGoneAt, diskGoneAt time.Time
					deadline := time.Now().Add(12 * time.Minute)
					for {
						vmi, err := env.VMI(ctx)
						Expect(err).NotTo(HaveOccurred())
						if vmi == nil && vmiGoneAt.IsZero() {
							vmiGoneAt = time.Now()
						}
						pvc, err := env.PVC(ctx, goneName)
						Expect(err).NotTo(HaveOccurred())
						if pvc == nil && diskGoneAt.IsZero() {
							diskGoneAt = time.Now()
						}
						if !vmiGoneAt.IsZero() && !diskGoneAt.IsZero() {
							break
						}
						if time.Now().After(deadline) {
							ExpectWithOffset(1, false,
								"timed out waiting for deletion: VMI gone=%t owned data claim %s gone=%t",
								!vmiGoneAt.IsZero(), goneName, !diskGoneAt.IsZero())
						}
						select {
						case <-ctx.Done():
							ExpectWithOffset(1, ctx.Err()).NotTo(HaveOccurred())
						case <-time.After(500 * time.Millisecond):
						}
					}
					Expect(vmiGoneAt).To(BeTemporally("<=", diskGoneAt),
						"the owned data disk was deleted before the guest's VMI disappeared")
					Expect(env.WaitGone(ctx, 12*time.Minute)).To(Succeed())

					allowed := map[string][]string{
						"DataVolume":            {rootName},
						"PersistentVolumeClaim": {rootName, keepName},
					}
					derived, err := env.WaitDerivedWithin(ctx, 6*time.Minute, allowed)
					Expect(err).NotTo(HaveOccurred())
					Expect(derived["DataVolume"]).To(ContainElement(rootName))
					Expect(derived["PersistentVolumeClaim"]).To(ContainElements(rootName, keepName))
					Expect(derived["PersistentVolumeClaim"]).NotTo(ContainElement(goneName),
						"an owned non-retained data disk must be deleted with the environment")
					for kind, names := range derived {
						for _, n := range names {
							Expect(allowed[kind]).To(ContainElement(n),
								"leftover %s %s after deletion", kind, n)
						}
					}

					// Retained objects carry the environment's labels but not its owner
					// reference, so they outlive it.
					for _, name := range []string{rootName, keepName} {
						pvc, err := env.PVC(ctx, name)
						Expect(err).NotTo(HaveOccurred())
						Expect(pvc).NotTo(BeNil(), "retained PVC %s is missing", name)
						Expect(pvc.Labels["ai.cubestack.io/vm-environment"]).To(Equal(env.Name))
						for _, ref := range pvc.OwnerReferences {
							Expect(ref.UID).NotTo(Equal(envUID),
								"retained PVC %s still has an owner reference to the deleted environment", name)
						}
					}
					rootDV, err := env.GetUnstructured(ctx, schema.GroupVersionKind{
						Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolume",
					}, env.Namespace, rootName)
					Expect(err).NotTo(HaveOccurred())
					Expect(rootDV).NotTo(BeNil(), "retained DataVolume %s is missing", rootName)
					Expect(rootDV.GetLabels()["ai.cubestack.io/vm-environment"]).To(Equal(env.Name))
					for _, ref := range rootDV.GetOwnerReferences() {
						Expect(ref.UID).NotTo(Equal(envUID),
							"retained DataVolume %s still has an owner reference to the deleted environment", rootName)
					}

					// The access surface is gone.
					svcName := "vm-" + env.Name + "-ssh"
					var svc corev1.Service
					err = acceptance.Client.Get(ctx,
						types.NamespacedName{Namespace: env.Namespace, Name: svcName}, &svc)
					Expect(err).To(HaveOccurred(), "Service %s still exists after deletion", svcName)
					consoleRoute, err := env.ConsoleRoute(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(consoleRoute).To(BeNil(), "console HTTPRoute still exists after deletion")

					if sharedConfigured {
						var sharedAfter corev1.PersistentVolumeClaim
						Expect(acceptance.Client.Get(ctx,
							types.NamespacedName{Namespace: acceptance.Namespace, Name: acceptance.SharedPVC},
							&sharedAfter)).To(Succeed(), "the shared PVC was deleted with the environment")
						Expect(sharedAfter.UID).To(Equal(sharedBefore.UID))
					} else {
						acceptance.Evidence.Skip(12, "shared volume not deleted", "VM_E2E_SHARED_PVC is not set")
					}

					// Recreating the environment under the same name adopts the retained
					// disks and their data.
					reused := createAcceptanceEnv(ctx, "vm12-del", mutate)
					Expect(reused.WaitReady(ctx)).To(Succeed(), "status of rebuilt environment: %s", reused.Summary())
					sess2 := openAcceptanceSSH(ctx, reused)
					Expect(guestReadMarker(ctx, sess2, "/root/vm12-root-marker")).To(Equal(rootMarker),
						"the retained system disk was not reused by the rebuilt environment")
					guestWaitMount(ctx, sess2, "/keep", 2*time.Minute)
					Expect(guestReadMarker(ctx, sess2, "/keep/vm12-keep-marker")).To(Equal(keepMarker),
						"the retained data disk was not reused by the rebuilt environment")

					// Remove the rebuilt environment and its retained disks so the run
					// leaves no test artifacts behind.
					Expect(reused.Delete(ctx)).To(Succeed())
					Expect(reused.WaitGone(ctx, 12*time.Minute)).To(Succeed())
					_, err = reused.WaitDerivedWithin(ctx, 6*time.Minute, allowed)
					Expect(err).NotTo(HaveOccurred())
					cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
					defer cancel()
					dv := &unstructured.Unstructured{}
					dv.SetGroupVersionKind(schema.GroupVersionKind{
						Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolume",
					})
					dv.SetNamespace(reused.Namespace)
					dv.SetName(rootName)
					_ = client.IgnoreNotFound(acceptance.Client.Delete(cleanupCtx, dv))
					for _, name := range []string{rootName, keepName} {
						pvc := &corev1.PersistentVolumeClaim{
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: reused.Namespace},
						}
						_ = client.IgnoreNotFound(acceptance.Client.Delete(cleanupCtx, pvc))
					}
					_, err = reused.WaitNoDerived(ctx, 5*time.Minute)
					Expect(err).NotTo(HaveOccurred())

					acceptance.Evidence.Pass(12, "deletion retention policy", acceptanceCommand(12),
						fmt.Sprintf("stoppedBeforeDiskDelete=%t (%s <= %s); deleted=%s; retained=[DataVolume/%s PVC/%s PVC/%s]; "+
							"rebuilt markers persisted=true; sharedPVC=%s; orphans=none",
							vmiGoneAt.Before(diskGoneAt) || vmiGoneAt.Equal(diskGoneAt),
							vmiGoneAt.UTC().Format(time.RFC3339Nano), diskGoneAt.UTC().Format(time.RFC3339Nano),
							goneName, rootName, rootName, keepName, sharedStatus(sharedConfigured)))
				})
		})
})

func launcherResourceQuantity(pod *corev1.Pod, resourceName corev1.ResourceName) (resource.Quantity, bool) {
	for _, c := range pod.Spec.Containers {
		if q, ok := c.Resources.Requests[resourceName]; ok {
			return q, true
		}
		if q, ok := c.Resources.Limits[resourceName]; ok {
			return q, true
		}
	}
	return resource.Quantity{}, false
}

func bwSummaryLines(out string) (header, data string) {
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if !strings.Contains(l, "BW average") {
			continue
		}
		header = l
		for j := i + 1; j < len(lines); j++ {
			if strings.TrimSpace(lines[j]) != "" {
				data = lines[j]
				break
			}
		}
		return header, data
	}
	return "", ""
}

func diskStatusByName(env *vmacceptance.Environment, name string) *aiv1alpha1.VMDiskStatus {
	for i := range env.Object().Status.DataDisks {
		if env.Object().Status.DataDisks[i].Name == name {
			return &env.Object().Status.DataDisks[i]
		}
	}
	return nil
}

func sharedStatus(configured bool) string {
	if !configured {
		return "fixture-unset"
	}
	return "preserved"
}
