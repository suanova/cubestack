//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/test/e2e/vmacceptance"
)

// The VMEnvironment P2 acceptance suite: the twenty acceptance items of the
// requirements document, run against a cluster somebody else owns.
//
// It is opt-in twice over — the make target sets VM_E2E, and TestE2E filters
// LabelAcceptance out unless a filter is given — because it boots real guests
// and creates real storage in a real namespace. Neither default can be reached
// by forgetting something.
//
// Items 3 (portal VNC/serial in a browser), 13's portal/underlay checks, 16
// (air-gapped install and upgrade drill) and 18 (node-failure rebuild) keep a
// manual half. The automated specs record their part in the evidence table and
// the runbook in test/e2e/vmacceptance/README.md says what still has to be
// recorded by hand in the issue.

const (
	envVMAcceptance    = "VM_E2E"
	envVMSkipPreflight = "VM_E2E_SKIP_PREFLIGHT"

	// vmAcceptanceUpLimit and vmStartLimit are the NFR-VM-02 budgets: P95
	// create-to-Ready at most 5 minutes and P95 Stopped-to-Running at most 3.
	vmAcceptanceUpLimit = 5 * time.Minute
	vmStartLimit        = 3 * time.Minute

	vmMigrateRequestedAnnotation = "ai.cubestack.io/migrate-requested-at"
)

var (
	// acceptance is nil until the VM branch of BeforeSuite runs. The specs fail
	// loudly rather than nil-panicking when someone passes a label filter without
	// VM_E2E.
	acceptance *vmacceptance.Suite
)

// setupVMAcceptance is the whole of the VM acceptance setup: a client, a
// report on the cluster, and a run namespace.
func setupVMAcceptance() {
	By("building the VM acceptance client")
	var err error
	acceptance, err = vmacceptance.NewSuite()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "building the client for the cluster in KUBECONFIG")

	By("checking the VM acceptance cluster preconditions")
	pf := vmacceptance.Preflight{
		Client:            acceptance.Client,
		Dialer:            acceptance.Dialer,
		AllowKind:         acceptance.AllowKind,
		Namespace:         acceptance.Namespace,
		PlatformNamespace: acceptance.PlatformNamespace,
		ImageName:         acceptance.ImageName,
		UnderlayPool:      acceptance.UnderlayPool,
		RoCEPool:          acceptance.RoCEPool,
	}
	var results []vmacceptance.Result
	acceptance.Cluster, results = pf.Run(context.Background())

	var failed []vmacceptance.Result
	for _, r := range results {
		_, _ = fmt.Fprintln(GinkgoWriter, r.String())
		_, _ = fmt.Fprintln(os.Stdout, r.String())
		if !r.Ok() {
			failed = append(failed, r)
		}
	}
	if len(failed) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "%d of %d preconditions failed:", len(failed), len(results))
		for _, r := range failed {
			fmt.Fprintf(&b, "\n  - %s: %v", r.Name, r.Err)
		}
		b.WriteString("\n\nThese are not optional. Fix them, or set VM_E2E_SKIP_PREFLIGHT=1 to " +
			"run anyway — results will be inconclusive.")
		if os.Getenv(envVMSkipPreflight) != "1" {
			Fail(b.String())
		}
		_, _ = fmt.Fprintln(GinkgoWriter, b.String())
		_, _ = fmt.Fprintln(os.Stdout, b.String())
	}

	By("preparing the run namespace " + acceptance.Namespace)
	ExpectWithOffset(1, acceptance.Setup(context.Background())).To(Succeed(),
		"creating the run namespace %s", acceptance.Namespace)
}

// teardownVMAcceptance removes the run namespace and prints the evidence
// table. The report is printed after teardown and not before: an Expect failure
// in this function would abort the rest of it, and a run that already failed
// somewhere else still needs its namespace cleaned up.
func teardownVMAcceptance() {
	if acceptance == nil {
		return
	}
	By("removing " + acceptance.Namespace)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	acceptance.TearDown(ctx)
	reportVMAcceptanceEvidence()
}

func reportVMAcceptanceEvidence() {
	if acceptance == nil || acceptance.Evidence == nil {
		return
	}
	if err := acceptance.Evidence.Flush(); err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "writing evidence: %v\n", err)
	}
	// stdout and not GinkgoWriter, which is buffered and emitted only for a failed
	// spec or under --ginkgo.v — neither of which vm-e2e asks for.
	_, _ = fmt.Fprint(os.Stdout, "\n"+acceptance.Evidence.Render())
}

// --- helpers ------------------------------------------------------------------

func requireAcceptance() {
	ExpectWithOffset(2, acceptance).NotTo(BeNil(),
		"the vm-acceptance specs need VM_E2E=1 (run `make -C operator vm-e2e`); "+
			"passing the label filter without it reached the kind-cluster setup instead")
}

// acceptanceCommand is the command line that selects one item, recorded in the
// evidence table next to its output summary.
func acceptanceCommand(item int) string {
	return fmt.Sprintf("make -C operator vm-e2e VM_E2E_LABELS='acceptance:%02d'", item)
}

// createAcceptanceEnv creates an environment in the run namespace and registers
// best-effort cleanup of it, even if the spec fails midway.
func createAcceptanceEnv(ctx context.Context, name string, mutate func(*aiv1alpha1.VMEnvironment)) *vmacceptance.Environment {
	requireAcceptance()
	env, err := acceptance.Create(ctx, name, mutate)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	registerAcceptanceCleanup(env)
	return env
}

// createAcceptanceEnvIn creates an environment in another namespace (item 13's
// second project) and registers cleanup.
func createAcceptanceEnvIn(ctx context.Context, namespace, name string, mutate func(*aiv1alpha1.VMEnvironment)) *vmacceptance.Environment {
	requireAcceptance()
	env, err := acceptance.CreateIn(ctx, namespace, name, mutate)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	registerAcceptanceCleanup(env)
	return env
}

func registerAcceptanceCleanup(env *vmacceptance.Environment) {
	DeferCleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
		defer cancel()
		if err := env.Delete(cleanupCtx); err != nil {
			_, _ = fmt.Fprintf(GinkgoWriter, "cleanup: deleting %s/%s: %v\n", env.Namespace, env.Name, err)
			return
		}
		if err := env.WaitGone(cleanupCtx, 10*time.Minute); err != nil {
			_, _ = fmt.Fprintf(GinkgoWriter, "cleanup: %s/%s did not finish deleting: %v\n", env.Namespace, env.Name, err)
		}
	})
}

func openAcceptanceSSH(ctx context.Context, env *vmacceptance.Environment) *vmacceptance.Session {
	sess, err := env.OpenSSH(ctx)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "opening ssh on %s; status: %s", env.Name, env.Summary())
	return sess
}

// guestRun runs a command in the guest with a default 2-minute deadline. A
// non-zero exit is returned in the result.
func guestRun(ctx context.Context, sess *vmacceptance.Session, command string) vmacceptance.SSHResult {
	return guestRunTimeout(ctx, 2*time.Minute, sess, command)
}

// guestRunTimeout runs a command in the guest with an explicit deadline.
func guestRunTimeout(ctx context.Context, timeout time.Duration, sess *vmacceptance.Session, command string) vmacceptance.SSHResult {
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := sess.Run(cmdCtx, command)
	ExpectWithOffset(2, err).NotTo(HaveOccurred(), "running %q in guest", command)
	return res
}

// guestRunOK runs a command and expects exit 0, returning stdout.
func guestRunOK(ctx context.Context, sess *vmacceptance.Session, command string) string {
	return guestRunOKTimeout(ctx, 2*time.Minute, sess, command)
}

// guestRunOKTimeout runs a command with an explicit deadline and expects exit 0.
func guestRunOKTimeout(ctx context.Context, timeout time.Duration, sess *vmacceptance.Session, command string) string {
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := sess.RunOK(cmdCtx, command)
	ExpectWithOffset(2, err).NotTo(HaveOccurred(), "running %q in guest", command)
	return out
}

// systemDiskForImage returns a system disk size that satisfies imageName's
// minimum, in case an optional fixture image has a larger one than the base.
func systemDiskForImage(ctx context.Context, imageName string) resource.Quantity {
	var img aiv1alpha1.VMImage
	ExpectWithOffset(2, acceptance.Client.Get(ctx, client.ObjectKey{Name: imageName}, &img)).
		To(Succeed(), "reading VMImage %q", imageName)
	size := acceptance.SystemDiskSize()
	if img.Spec.MinSystemDisk.Cmp(size) > 0 {
		size = img.Spec.MinSystemDisk.DeepCopy()
	}
	return size
}

// guestWaitMount waits until path is a mount point in the guest.
func guestWaitMount(ctx context.Context, sess *vmacceptance.Session, path string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		res := guestRunTimeout(ctx, 30*time.Second, sess, fmt.Sprintf("findmnt -no SOURCE %s", path))
		if res.ExitCode == 0 {
			return
		}
		if time.Now().After(deadline) {
			out := guestRunTimeout(ctx, 30*time.Second, sess, "findmnt -R / | head -40")
			ExpectWithOffset(2, false, "%s is not a mount point in the guest after %s; findmnt: %s",
				path, timeout, out.Stdout)
		}
		select {
		case <-ctx.Done():
			ExpectWithOffset(2, ctx.Err()).NotTo(HaveOccurred())
		case <-time.After(2 * time.Second):
		}
	}
}

// guestWriteFile writes content into path as root in the guest, using base64 so
// no quoting issue can alter the bytes.
func guestWriteFile(ctx context.Context, sess *vmacceptance.Session, path, content, mode string) {
	encoded := base64.StdEncoding.EncodeToString([]byte(content))
	cmd := fmt.Sprintf("printf '%%s' '%s' | base64 -d | sudo tee %s >/dev/null && sudo chmod %s %s",
		encoded, path, mode, path)
	guestRunOK(ctx, sess, cmd)
}

// guestWriteMarker writes a one-line marker file as root.
func guestWriteMarker(ctx context.Context, sess *vmacceptance.Session, path, marker string) {
	cmd := fmt.Sprintf("printf '%%s\\n' '%s' | sudo tee %s >/dev/null", marker, path)
	guestRunOK(ctx, sess, cmd)
}

// guestReadMarker reads a one-line marker file as root.
func guestReadMarker(ctx context.Context, sess *vmacceptance.Session, path string) string {
	out := guestRunOK(ctx, sess, fmt.Sprintf("sudo cat %s", path))
	return strings.TrimSpace(out)
}

// requireGuestPython fails with a clear message if the guest image has no
// python3; the network and application-port probes run in the guest.
func requireGuestPython(ctx context.Context, sess *vmacceptance.Session) {
	res := guestRunTimeout(ctx, 30*time.Second, sess, "python3 --version")
	ExpectWithOffset(1, res.ExitCode).To(Equal(0),
		"python3 is required in the guest image for the acceptance probes; stderr: %s", res.Stderr)
}

// guestTCPReachable probes host:port from inside the guest with a 3-second
// timeout. It returns whether a TCP connection succeeded and the probe's exit
// code (0 reachable, 1 unreachable, anything else a probe failure).
func guestTCPReachable(ctx context.Context, sess *vmacceptance.Session, host string, port int) (bool, int) {
	cmd := fmt.Sprintf(
		`python3 -c 'import socket,sys; s=socket.socket(); s.settimeout(3); sys.exit(0 if s.connect_ex(("%s",%d))==0 else 1)'`,
		host, port)
	res := guestRunTimeout(ctx, 30*time.Second, sess, cmd)
	if res.ExitCode != 0 && res.ExitCode != 1 {
		ExpectWithOffset(2, false, "probe from guest to %s:%d failed (exit %d): stdout=%q stderr=%q",
			host, port, res.ExitCode, res.Stdout, res.Stderr)
	}
	return res.ExitCode == 0, res.ExitCode
}

// guestLocalTCPOpen reports whether the guest can connect to 127.0.0.1:port.
func guestLocalTCPOpen(ctx context.Context, sess *vmacceptance.Session, port int) bool {
	cmd := fmt.Sprintf(
		`python3 -c 'import socket,sys; s=socket.socket(); s.settimeout(1); sys.exit(0 if s.connect_ex(("127.0.0.1",%d))==0 else 1)'`,
		port)
	res := guestRunTimeout(ctx, 15*time.Second, sess, cmd)
	return res.ExitCode == 0
}

// guestWaitListening waits until the guest's local listener on port accepts.
func guestWaitListening(ctx context.Context, sess *vmacceptance.Session, port int, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		if guestLocalTCPOpen(ctx, sess, port) {
			return
		}
		if time.Now().After(deadline) {
			log := guestRunTimeout(ctx, 15*time.Second, sess, "sudo cat /tmp/cubestack-ports.log 2>/dev/null || true")
			ExpectWithOffset(2, false, "guest listener on port %d did not start within %s; log: %s",
				port, timeout, log.Stdout)
		}
		select {
		case <-ctx.Done():
			ExpectWithOffset(2, ctx.Err()).NotTo(HaveOccurred())
		case <-time.After(time.Second):
		}
	}
}

// httpGet fetches url through the run's dialer.
func httpGet(ctx context.Context, url string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := acceptance.Dialer.HTTPClient().Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return resp.StatusCode, string(body), nil
}

// tcpEcho sends payload to addr and expects the same bytes back.
func tcpEcho(ctx context.Context, addr, payload string) (string, error) {
	conn, err := acceptance.Dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write([]byte(payload)); err != nil {
		return "", err
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

// udpEcho sends payload to addr and expects the same bytes back.
func udpEcho(ctx context.Context, addr, payload string) (string, error) {
	conn, err := acceptance.Dialer.DialUDP(ctx, addr)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write([]byte(payload)); err != nil {
		return "", err
	}
	buf := make([]byte, len(payload))
	n, err := conn.Read(buf)
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}

// waitAcceptedFalseReason waits until Accepted=False carries one of reasons.
func waitAcceptedFalseReason(ctx context.Context, env *vmacceptance.Environment, timeout time.Duration, reasons ...string) *metav1.Condition {
	err := env.WaitUntil(ctx, timeout, "Accepted=False "+strings.Join(reasons, "|"), func(e *aiv1alpha1.VMEnvironment) bool {
		c := apimeta.FindStatusCondition(e.Status.Conditions, string(aiv1alpha1.ConditionAccepted))
		return c != nil && c.Status == metav1.ConditionFalse && slices.Contains(reasons, c.Reason)
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return env.Condition(aiv1alpha1.ConditionAccepted)
}

// waitAcceptedTrue waits until Accepted=True with a non-empty reason.
func waitAcceptedTrue(ctx context.Context, env *vmacceptance.Environment, timeout time.Duration) *metav1.Condition {
	err := env.WaitUntil(ctx, timeout, "Accepted=True", func(e *aiv1alpha1.VMEnvironment) bool {
		c := apimeta.FindStatusCondition(e.Status.Conditions, string(aiv1alpha1.ConditionAccepted))
		return c != nil && c.Status == metav1.ConditionTrue
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "env: %s", env.Summary())
	return env.Condition(aiv1alpha1.ConditionAccepted)
}

// waitNoLauncherPods waits until no virt-launcher pod for env remains.
func waitNoLauncherPods(ctx context.Context, env *vmacceptance.Environment, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		pods, err := env.LauncherPods(ctx)
		if err == nil && len(pods) == 0 {
			return
		}
		if time.Now().After(deadline) {
			names := make([]string, 0, len(pods))
			for i := range pods {
				names = append(names, pods[i].Name)
			}
			ExpectWithOffset(1, false, "launcher pods still present after %s: %v (last error: %v)", timeout, names, err)
		}
		select {
		case <-ctx.Done():
			ExpectWithOffset(1, ctx.Err()).NotTo(HaveOccurred())
		case <-time.After(time.Second):
		}
	}
}

// p95 returns the nearest-rank 95th percentile of ds.
func p95(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	idx := int(math.Ceil(0.95*float64(len(s)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(s) {
		idx = len(s) - 1
	}
	return s[idx]
}

// describeDurations renders sample count, min/avg/p95/max and the raw values.
func describeDurations(ds []time.Duration) string {
	if len(ds) == 0 {
		return "samples=0"
	}
	var sum time.Duration
	minD, maxD := ds[0], ds[0]
	raw := make([]string, 0, len(ds))
	for _, d := range ds {
		sum += d
		if d < minD {
			minD = d
		}
		if d > maxD {
			maxD = d
		}
		raw = append(raw, d.Round(time.Second).String())
	}
	avg := sum / time.Duration(len(ds))
	return fmt.Sprintf("samples=%d min=%s avg=%s p95=%s max=%s raw=[%s]",
		len(ds), minD.Round(time.Second), avg.Round(time.Second), p95(ds).Round(time.Second),
		maxD.Round(time.Second), strings.Join(raw, ","))
}

func ptrInt32(v int32) *int32 { return &v }
func ptrBool(v bool) *bool    { return &v }
func qty(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

// portServerScript is the guest-side listener the application-port spec starts.
// It answers HTTP on 8080, echoes TCP on 9000 and echoes UDP on 9001.
const portServerScript = `import socket, threading

def serve_http(conn):
    try:
        conn.recv(65536)
        body = b"cubestack-port-check\n"
        conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: "
                     + str(len(body)).encode()
                     + b"\r\nConnection: close\r\n\r\n" + body)
    finally:
        conn.close()

def http_loop():
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("0.0.0.0", 8080))
    s.listen(16)
    while True:
        c, _ = s.accept()
        threading.Thread(target=serve_http, args=(c,), daemon=True).start()

def tcp_loop():
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("0.0.0.0", 9000))
    s.listen(16)
    while True:
        c, _ = s.accept()
        def handle(c=c):
            try:
                while True:
                    d = c.recv(4096)
                    if not d:
                        break
                    c.sendall(d)
            finally:
                c.close()
        threading.Thread(target=handle, daemon=True).start()

def udp_loop():
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("0.0.0.0", 9001))
    while True:
        data, addr = s.recvfrom(4096)
        s.sendto(data, addr)

threading.Thread(target=http_loop, daemon=True).start()
threading.Thread(target=tcp_loop, daemon=True).start()
threading.Thread(target=udp_loop, daemon=True).start()
threading.Event().wait()
`

// startPortServer writes and launches portServerScript in the guest.
func startPortServer(ctx context.Context, sess *vmacceptance.Session) {
	guestWriteFile(ctx, sess, "/tmp/cubestack-ports.py", portServerScript, "0644")
	guestRunOK(ctx, sess, "nohup python3 /tmp/cubestack-ports.py </dev/null >/tmp/cubestack-ports.log 2>&1 & echo started")
	for _, port := range []int{8080, 9000, 9001} {
		guestWaitListening(ctx, sess, port, 60*time.Second)
	}
}
