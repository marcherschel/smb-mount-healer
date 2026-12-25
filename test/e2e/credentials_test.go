//go:build e2e

package e2e

import (
	"maps"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/onsi/gomega"

	"github.com/marcherschel/smb-mount-healer/api/v1alpha1"
	"github.com/marcherschel/smb-mount-healer/internal/metrics"
	"github.com/marcherschel/smb-mount-healer/test/e2e/framework"
)

// e2eBackoffBase is controlplane.remediation.backoffBase of values-e2e.yaml.
const e2eBackoffBase = 20 * time.Second

// TestS18ExpiredCredentials: the samba account gets a new password that the
// node-stage Secret does not know. Nothing happens while the cifs session
// lives. Once the session is dropped (the server itself stays up) the
// kernel cannot log in again: the mounts break with stat_error and the
// episode ends verify_failed, because the re-stage uses the same Secret.
// After the backoff the next episode repeats that, now triggered by
// not_mountpoint: the replacement pods never got a mount. Once the password
// matches again everything recovers, through kubelet's own mount retry or
// the next episode, whichever comes first.
func TestS18ExpiredCredentials(t *testing.T) {
	f := framework.New(t, framework.ClearQuarantines())
	g := f.G
	f.WaitBaseline()
	cp0 := f.Metrics(metrics.ComponentControlPlane)
	user, password := f.Fixtures.Credentials()

	t.Cleanup(func() { f.Samba.SetPassword(user, password) })
	f.Samba.SetPassword(user, password+"-rotated")
	rotated := time.Now()
	f.Logf("samba password of %s changed, the node-stage Secret keeps the old one", user)
	g.Consistently(func(g gomega.Gomega) {
		g.Expect(f.NewRemediations()).To(gomega.BeEmpty())
		for _, m := range f.SmbMounts() {
			g.Expect(m.Status.Health).To(gomega.Equal(v1alpha1.HealthHealthy), "smbm %s", m.Name)
		}
	}).Should(gomega.Succeed(), "nothing happens while the cifs session lives")
	g.Expect(heartbeatsSince(f, rotated.Add(5*time.Second))).To(gomega.BeTrue(), "writes still reach samba")

	dropped := time.Now()
	f.Samba.DropSessions()
	f.Logf("samba sessions dropped")

	first := f.WaitRemediation(v1alpha1.OutcomeVerifyFailed)
	f.Logf("probe errors: %v", probeDetails(f, dropped))
	f.Logf("remediation %s trace %s, trigger %v %v", first.Name, framework.FormatTrace(framework.StageTraceOf(first)),
		first.Spec.Trigger.Reasons, first.Spec.Trigger.SmbMounts)
	g.Expect(first.Spec.Trigger.Reasons).To(gomega.ConsistOf(v1alpha1.TriggerStatError), "a refused login fails fast")
	checkScaledBackUnmounted(f, first)

	// Mounts confirmed Broken while the first episode ran may get their own
	// episode, which no backoff delays; follow a mount the first one covered.
	mount := first.Spec.Trigger.SmbMounts[0]
	var second *v1alpha1.SmbMountRemediation
	g.Eventually(func(g gomega.Gomega) {
		second = nil
		for _, r := range f.NewRemediations() {
			if r.Name != first.Name && slices.Contains(r.Spec.Trigger.SmbMounts, mount) {
				second = r.DeepCopy()
				break
			}
		}
		g.Expect(second).NotTo(gomega.BeNil(), "a second remediation of %s", mount)
		g.Expect(second.Status.Stage).To(gomega.Equal(v1alpha1.StageDone))
	}).WithTimeout(framework.RemediationTimeout).Should(gomega.Succeed())
	f.Logf("remediation %s trace %s, trigger %v %v", second.Name, framework.FormatTrace(framework.StageTraceOf(second)),
		second.Spec.Trigger.Reasons, second.Spec.Trigger.SmbMounts)
	g.Expect(second.Status.Outcome).To(gomega.Equal(v1alpha1.OutcomeVerifyFailed))
	g.Expect(second.Spec.Trigger.Reasons).To(gomega.ContainElement(v1alpha1.TriggerNotMountpoint))
	g.Expect(first.Status.StageEnteredTime).NotTo(gomega.BeNil())
	g.Expect(second.CreationTimestamp.Time).To(gomega.BeTemporally(">=", first.Status.StageEnteredTime.Add(e2eBackoffBase)),
		"the second remediation waited for the backoff")
	checkScaledBackUnmounted(f, second)
	g.Expect(framework.Delta(cp0, f.Metrics(metrics.ComponentControlPlane)).
		Get(metrics.RemediationSuppressedTotal, metrics.LabelReason, string(v1alpha1.SuppressionBackoff))).
		To(gomega.BeNumerically(">=", 1), "remediation_suppressed{backoff}")

	f.Samba.SetPassword(user, password)
	restored := time.Now()
	f.Logf("samba password restored")
	f.WaitBaseline()
	f.Logf("baseline %s after the password was restored", time.Since(restored).Round(time.Second))
	for _, w := range sambaWorkloads() {
		checkWorkloadHealthy(f, w, dropped)
	}
	for _, r := range f.NewRemediations() {
		f.Logf("remediation %s: trigger %v, outcome %s", r.Name, r.Spec.Trigger.Reasons, r.Status.Outcome)
	}
}

// checkScaledBackUnmounted asserts that remediation r (verify_failed) left
// its workloads at their original replicas, with no pod ready: they wait in
// ContainerCreating for a mount that keeps failing.
func checkScaledBackUnmounted(f *framework.F, r *v1alpha1.SmbMountRemediation) {
	f.T.Helper()
	f.G.Expect(r.Status.Verification).To(gomega.ContainElement(gomega.HaveField("Result", v1alpha1.VerificationFailed)))
	f.G.Expect(r.Status.Scope).NotTo(gomega.BeNil())
	f.G.Expect(r.Status.Scope.Workloads).NotTo(gomega.BeEmpty())
	for _, w := range r.Status.Scope.Workloads {
		spec, ready, err := f.Fixtures.Replicas(w.Name)
		f.G.Expect(err).NotTo(gomega.HaveOccurred())
		f.G.Expect(spec).To(gomega.Equal(f.Fixtures.Workload(w.Name).Replicas), "spec replicas of %s after %s", w.Name, r.Name)
		f.G.Expect(ready).To(gomega.BeZero(), "ready replicas of %s after %s", w.Name, r.Name)
	}
}

var probeDetailRE = regexp.MustCompile(`"detail":"((?:stat|statfs): [^"]+)"`)

// probeDetails are the distinct stat/statfs errors the agent's worker logged
// since t. Which errno a refused login becomes depends on the kernel and on
// the server's NT status, so the test only reports it.
func probeDetails(f *framework.F, since time.Time) []string {
	f.T.Helper()
	seen := map[string]bool{}
	for _, m := range probeDetailRE.FindAllStringSubmatch(f.PodLogs(framework.HealerNamespace, workerPod(f).Name, "", since), -1) {
		seen[m[1]] = true
	}
	return slices.Sorted(maps.Keys(seen))
}
