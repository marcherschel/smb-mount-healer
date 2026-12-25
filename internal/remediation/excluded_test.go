package remediation

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/marcherschel/smb-mount-healer/api/v1alpha1"
	"github.com/marcherschel/smb-mount-healer/internal/command"
)

func (w *world) exclude(names ...string) {
	for _, n := range names {
		w.workloads[dep(n).String()].Excluded = true
	}
}

func excludedTriggerIn(w *world, rems ...v1alpha1.SmbMountRemediation) TriggerInput {
	in := triggerIn(w, rems...)
	in.Workloads = w.obs().Workloads
	return in
}

func TestTriggerExcluded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		exclude string
		prep    func(w *world)
		want    bool
	}{
		{name: "owner of the broken pod", exclude: "app", want: true},
		{name: "co-tenant of the dead globalmount", exclude: "co", want: true},
		{name: "shares only a healthy sibling PV", exclude: "other"},
		{name: "co-tenant of a sibling PV that is not healthy", exclude: "other", want: true,
			prep: func(w *world) { w.mounts["pv-b"].Status.Health = v1alpha1.HealthSuspect }},
		{name: "co-tenant pod already terminating", exclude: "co",
			prep: func(w *world) { w.pods[1].Terminating = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			w.exclude(tc.exclude)
			if tc.prep != nil {
				tc.prep(w)
			}
			d := Trigger(excludedTriggerIn(w), testCfg())
			if got := d.Suppressed[smA] == v1alpha1.SuppressionExcluded; got != tc.want || (d.Create == nil) != tc.want {
				t.Fatalf("suppressed=%v create=%v, want excluded=%v", d.Suppressed, d.Create != nil, tc.want)
			}
			if tc.want && !slices.Equal(d.Excluded[smA], []string{dep(tc.exclude).String()}) {
				t.Fatalf("excluded = %v", d.Excluded)
			}
			// Trigger and planning must agree, or a skipped episode, which
			// does not back off, would be created again and again.
			obj := workloadRem()
			w.runUntil(t, obj, testCfg(), v1alpha1.StagePlanning)
			w.step(t, obj, testCfg())
			if got := obj.Status.Outcome == v1alpha1.OutcomeSkippedExcluded; got != tc.want {
				t.Fatalf("planning: outcome %q, want excluded=%v", obj.Status.Outcome, tc.want)
			}
		})
	}
}

// TestTriggerExcludedLeavesOtherFindings: an excluded workload's mount stays
// broken for as long as nobody acts, so it must not starve the node's other
// findings.
func TestTriggerExcludedLeavesOtherFindings(t *testing.T) {
	w := newWorld()
	w.exclude("app")
	w.addMount("pv-c", v1alpha1.HealthBroken, &v1alpha1.GlobalmountStatus{Mounted: true, FSType: "cifs", DirExists: true})
	w.addWorkload("third", 1, "pv-c")
	w.addPod("third", "third-1", "u-third-1", map[string]v1alpha1.Health{"pv-c": v1alpha1.HealthBroken})
	d := Trigger(excludedTriggerIn(w), testCfg())
	if d.Create == nil || !slices.Equal(d.Create.Spec.Trigger.SmbMounts, []string{v1alpha1.SmbMountName(testNode, "pv-c")}) ||
		d.Suppressed[smA] != v1alpha1.SuppressionExcluded {
		t.Fatalf("decision %+v", d)
	}

	// The reason does not flip while another remediation runs on the node.
	active := finished("old", testNode, t0, false, v1alpha1.SmbMountName(testNode, "pv-c"))
	active.Status.Stage = v1alpha1.StageDraining
	d = Trigger(excludedTriggerIn(w, active), testCfg())
	if d.Create != nil || d.Suppressed[smA] != v1alpha1.SuppressionExcluded {
		t.Fatalf("decision with an active remediation %+v", d)
	}

	// Sweeps still run.
	w = newWorld()
	w.exclude("app")
	addSweepMount(w)
	if d := Trigger(excludedTriggerIn(w), testCfg()); d.Create == nil || d.Create.Spec.Type != S {
		t.Fatalf("no sweep next to an excluded finding: %+v", d)
	}
}

func TestSkippedExcludedDoesNotBackOff(t *testing.T) {
	w := newWorld()
	r := finished("a", testNode, t0.Add(-time.Minute), false, smA)
	r.Status.Transitions = []v1alpha1.StageTransition{
		{From: v1alpha1.StagePlanning, To: v1alpha1.StageFinalizing, Reason: ReasonExcluded},
		{From: v1alpha1.StageFinalizing, To: v1alpha1.StageDone, Reason: ReasonFinalized},
	}
	if d := Trigger(excludedTriggerIn(w, r), testCfg()); d.Create == nil {
		t.Fatalf("backed off after a skipped_excluded episode: %+v", d)
	}
}

// TestExcludedCoTenantAppearsWhileDraining: a pod of an excluded workload
// that shows up during the episode is never scaled.
func TestExcludedCoTenantAppearsWhileDraining(t *testing.T) {
	w, obj, cfg := at(t, W, v1alpha1.StageDraining, func(w *world) { w.autoDrain = false })
	w.addWorkload("late", 3, "pv-a")
	w.exclude("late")
	w.addPod("late", "late-1", "u-late-1", map[string]v1alpha1.Health{"pv-a": v1alpha1.HealthHealthy})
	for i := 0; i < 400 && !obj.Status.Stage.Terminal(); i++ {
		for _, c := range cmdsOf[command.ScaleWorkload](w.step(t, obj, cfg).Commands) {
			if c.Workload == dep("late") {
				t.Fatalf("scaled the excluded workload: %+v", c)
			}
		}
		w.now = w.now.Add(3 * time.Second)
	}
	if !obj.Status.Stage.Terminal() || w.workloads[dep("late").String()].Replicas != 3 {
		t.Fatalf("stage %s, replicas %d", obj.Status.Stage, w.workloads[dep("late").String()].Replicas)
	}
}

// TestExcludedWhileScaledDownIsRestored: annotating a workload the episode
// already scaled to 0 must not strand it there.
func TestExcludedWhileScaledDownIsRestored(t *testing.T) {
	w, obj, cfg := at(t, W, v1alpha1.StageAwaitingUnstage, nil)
	w.exclude("app", "co")
	for i := 0; i < 400 && !obj.Status.Stage.Terminal(); i++ {
		w.step(t, obj, cfg)
		w.now = w.now.Add(3 * time.Second)
	}
	if got := w.workloads[dep("app").String()].Replicas; got != 2 || obj.Status.Outcome != v1alpha1.OutcomeHealed {
		t.Fatalf("replicas %d, outcome %q", got, obj.Status.Outcome)
	}
}

func TestExcludedMessageIsBounded(t *testing.T) {
	names := make([]string, 200)
	for i := range names {
		names[i] = "Deployment/media/app"
	}
	if m := ExcludedMessage(names); !strings.Contains(m, "and 190 more") || len(m) > 1024 {
		t.Fatalf("message (%d bytes): %s", len(m), m)
	}
}
