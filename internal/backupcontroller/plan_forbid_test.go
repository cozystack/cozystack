package backupcontroller

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	cron "github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/factory"
)

// planTestNow is the clock of the Plan reconciles in these tests, half a
// minute past a tick and far from the real clock, so the run a test derives
// is the one the Plan sees due only if the Plan reads the injected clock.
var planTestNow = time.Date(2026, 1, 1, 12, 0, 30, 0, time.UTC)

// planEveryMinute has a tick inside the starting deadline of every reconcile,
// and forbids overlapping runs.
func planEveryMinute() *backupsv1alpha1.Plan {
	return &backupsv1alpha1.Plan{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "tenant-foo", UID: "plan-uid"},
		Spec: backupsv1alpha1.PlanSpec{
			Schedule:          backupsv1alpha1.PlanSchedule{Cron: "* * * * *"},
			ConcurrencyPolicy: backupsv1alpha1.PlanConcurrencyForbid,
		},
	}
}

// planHourly ticks at 12:00 of planTestNow and then once an hour, so a held
// run's deadline passes long before the next tick.
func planHourly() *backupsv1alpha1.Plan {
	p := planEveryMinute()
	p.Spec.Schedule.Cron = "0 * * * *"
	return p
}

// at is clock, in time.TimeOnly form, on planTestNow's day.
func at(clock string) time.Time {
	t, err := time.Parse(time.TimeOnly, clock)
	if err != nil {
		panic(err)
	}
	return time.Date(planTestNow.Year(), planTestNow.Month(), planTestNow.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
}

func runName(p *backupsv1alpha1.Plan, tick time.Time) string {
	return factory.BackupJob(p, tick).Name
}

// dueJobNameAt is the name of the run the Plan starts at now: the newest tick
// within startingDeadline.
func dueJobNameAt(t *testing.T, p *backupsv1alpha1.Plan, now time.Time) string {
	t.Helper()
	sch, err := cron.ParseStandard(p.Spec.Schedule.Cron)
	if err != nil {
		t.Fatalf("parse cron: %v", err)
	}
	var newest time.Time
	for tick := sch.Next(now.Add(-startingDeadline)); !tick.After(now); tick = sch.Next(tick) {
		newest = tick
	}
	if newest.IsZero() {
		t.Fatalf("no tick of %q is due at %s", p.Spec.Schedule.Cron, now)
	}
	return runName(p, newest)
}

func dueJobName(t *testing.T, p *backupsv1alpha1.Plan) string {
	t.Helper()
	return dueJobNameAt(t, p, planTestNow)
}

// planRun is a BackupJob created an hour before planTestNow, well inside the
// hold ceiling.
func planRun(p *backupsv1alpha1.Plan, name string, phase backupsv1alpha1.BackupJobPhase, owned bool) *backupsv1alpha1.BackupJob {
	j := &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: p.Namespace, UID: types.UID(name + "-uid"), CreationTimestamp: metav1.NewTime(planTestNow.Add(-time.Hour))},
		Status:     backupsv1alpha1.BackupJobStatus{Phase: phase},
	}
	if owned {
		controller := true
		j.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: backupsv1alpha1.GroupVersion.String(),
			Kind:       "Plan",
			Name:       p.Name,
			UID:        p.UID,
			Controller: &controller,
		}}
	}
	return j
}

// planFixture drives the PlanReconciler against a fake apiserver with a clock
// a test can move. The reconciler reads the runs through a cache that can be
// told to miss some, and confirms through an uncached reader that cannot.
type planFixture struct {
	t   *testing.T
	c   client.WithWatch
	r   *PlanReconciler
	now time.Time
	key types.NamespacedName
	// runCreates and statusWrites count successful writes.
	runCreates   int
	statusWrites int
	patches      int
	// listOrder, when set, rearranges every BackupJob list the reconciler
	// reads, standing in for a cache that lists in no fixed order.
	listOrder func(items []backupsv1alpha1.BackupJob)
	// cacheMisses names BackupJobs the cache has not seen yet.
	cacheMisses map[string]bool
	// apiListErr fails the BackupJob lists of the uncached reader.
	apiListErr error
	// apiLists counts the BackupJob lists of the uncached reader.
	apiLists int
	// cacheListErr fails the BackupJob lists of the cache.
	cacheListErr error
	// funcs are the hooks in effect; base are the fixture's own, which a
	// test restores after injecting a failure.
	funcs, base interceptor.Funcs
}

func newPlanFixture(t *testing.T, p *backupsv1alpha1.Plan, objs ...client.Object) *planFixture {
	t.Helper()
	s := newReconcilerScheme(t)
	f := &planFixture{
		t:           t,
		now:         planTestNow,
		key:         types.NamespacedName{Namespace: p.Namespace, Name: p.Name},
		cacheMisses: map[string]bool{},
	}
	f.c = fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(append([]client.Object{p}, objs...)...).
		WithStatusSubresource(p).
		Build()
	f.base = interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			// The apiserver stamps the creation time; the fake client does
			// not, and the hold ceiling reads it.
			obj.SetCreationTimestamp(metav1.NewTime(f.now))
			if err := cl.Create(ctx, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*backupsv1alpha1.BackupJob); ok {
				f.runCreates++
			}
			return nil
		},
		SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := cl.SubResource(sub).Update(ctx, obj, opts...); err != nil {
				return err
			}
			f.statusWrites++
			return nil
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			f.patches++
			return cl.Patch(ctx, obj, patch, opts...)
		},
	}
	f.funcs = f.base
	f.rebuild()
	return f
}

func (f *planFixture) rebuild() {
	apiFuncs := f.funcs
	cachedFuncs := f.funcs
	apiFuncs.List = func(ctx context.Context, cl client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
		list := cl.List
		if f.funcs.List != nil {
			list = func(ctx context.Context, obj client.ObjectList, opts ...client.ListOption) error {
				return f.funcs.List(ctx, cl, obj, opts...)
			}
		}
		if err := list(ctx, obj, opts...); err != nil {
			return err
		}
		if jobs, ok := obj.(*backupsv1alpha1.BackupJobList); ok && f.listOrder != nil {
			f.listOrder(jobs.Items)
		}
		return nil
	}
	listed := apiFuncs.List
	apiFuncs.List = func(ctx context.Context, cl client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
		if _, ok := obj.(*backupsv1alpha1.BackupJobList); ok {
			f.apiLists++
			if f.apiListErr != nil {
				return f.apiListErr
			}
		}
		return listed(ctx, cl, obj, opts...)
	}
	cachedFuncs.List = func(ctx context.Context, cl client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
		if _, ok := obj.(*backupsv1alpha1.BackupJobList); ok && f.cacheListErr != nil {
			return f.cacheListErr
		}
		if err := listed(ctx, cl, obj, opts...); err != nil {
			return err
		}
		if jobs, ok := obj.(*backupsv1alpha1.BackupJobList); ok {
			jobs.Items = slices.DeleteFunc(jobs.Items, func(j backupsv1alpha1.BackupJob) bool { return f.cacheMisses[j.Name] })
		}
		return nil
	}
	f.r = &PlanReconciler{
		Client:            interceptor.NewClient(f.c, cachedFuncs),
		APIReader:         interceptor.NewClient(f.c, apiFuncs),
		Scheme:            f.c.Scheme(),
		ReportingInstance: "backup-controller-0",
		now:               func() time.Time { return f.now },
	}
}

// intercept replaces the hooks for one kind of call and rewires the
// reconciler.
func (f *planFixture) intercept(change func(funcs *interceptor.Funcs)) {
	change(&f.funcs)
	f.rebuild()
}

// restore drops every injected hook.
func (f *planFixture) restore() {
	f.funcs = f.base
	f.rebuild()
}

// failEventCreates makes every Event create fail with err.
func (f *planFixture) failEventCreates(err error) {
	f.intercept(func(funcs *interceptor.Funcs) {
		create := funcs.Create
		funcs.Create = func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*eventsv1.Event); ok {
				return err
			}
			return create(ctx, cl, obj, opts...)
		}
	})
}

func (f *planFixture) reconcile() (ctrl.Result, error) {
	return f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: f.key})
}

// pass runs one reconcile that must succeed and returns its result.
func (f *planFixture) pass() ctrl.Result {
	f.t.Helper()
	res, err := f.reconcile()
	if err != nil {
		f.t.Fatalf("Reconcile at %s: %v", f.now.Format(time.TimeOnly), err)
	}
	return res
}

// passAt moves the clock to clock, on planTestNow's day, and runs one pass.
func (f *planFixture) passAt(clock string) ctrl.Result {
	f.t.Helper()
	f.now = at(clock)
	return f.pass()
}

func (f *planFixture) plan() *backupsv1alpha1.Plan {
	f.t.Helper()
	got := &backupsv1alpha1.Plan{}
	if err := f.c.Get(context.Background(), f.key, got); err != nil {
		f.t.Fatalf("get Plan: %v", err)
	}
	return got
}

// recordSchedule gives p the record a pass of the controller would leave:
// lastScheduleTime, and a Ready condition set for its current spec.
func recordSchedule(p *backupsv1alpha1.Plan, through time.Time) {
	recorded := metav1.NewTime(through)
	p.Status.LastScheduleTime = &recorded
	p.Status.Conditions = append(p.Status.Conditions, metav1.Condition{
		Type: backupsv1alpha1.PlanConditionReady, Status: metav1.ConditionTrue, Reason: "Scheduled",
		LastTransitionTime: recorded, ObservedGeneration: p.Generation,
	})
}

// lastScheduleTime is the Plan's status.lastScheduleTime, zero when unset.
func (f *planFixture) lastScheduleTime() time.Time {
	f.t.Helper()
	if t := f.plan().Status.LastScheduleTime; t != nil {
		return t.Time
	}
	return time.Time{}
}

// editSpec changes the Plan's spec as a user would; the apiserver bumps the
// generation of a spec change, the fake client does not.
func (f *planFixture) editSpec(change func(spec *backupsv1alpha1.PlanSpec)) {
	f.t.Helper()
	p := f.plan()
	change(&p.Spec)
	p.Generation++
	if err := f.c.Update(context.Background(), p); err != nil {
		f.t.Fatalf("update the Plan: %v", err)
	}
}

// failRunCreates makes every BackupJob create fail with err.
func (f *planFixture) failRunCreates(err error) {
	f.intercept(func(funcs *interceptor.Funcs) {
		create := funcs.Create
		funcs.Create = func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*backupsv1alpha1.BackupJob); ok {
				return err
			}
			return create(ctx, cl, obj, opts...)
		}
	})
}

func (f *planFixture) jobs() []string {
	f.t.Helper()
	jobs := &backupsv1alpha1.BackupJobList{}
	if err := f.c.List(context.Background(), jobs, client.InNamespace(f.key.Namespace)); err != nil {
		f.t.Fatalf("list BackupJobs: %v", err)
	}
	names := make([]string, 0, len(jobs.Items))
	for _, j := range jobs.Items {
		names = append(names, j.Name)
	}
	return names
}

func (f *planFixture) events() []eventsv1.Event {
	f.t.Helper()
	evs := &eventsv1.EventList{}
	if err := f.c.List(context.Background(), evs, client.InNamespace(f.key.Namespace)); err != nil {
		f.t.Fatalf("list Events: %v", err)
	}
	return evs.Items
}

func (f *planFixture) setPhase(name string, phase backupsv1alpha1.BackupJobPhase) {
	f.t.Helper()
	j := &backupsv1alpha1.BackupJob{}
	if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: f.key.Namespace, Name: name}, j); err != nil {
		f.t.Fatalf("get BackupJob %s: %v", name, err)
	}
	j.Status.Phase = phase
	if err := f.c.Update(context.Background(), j); err != nil {
		f.t.Fatalf("update BackupJob %s: %v", name, err)
	}
}

func (f *planFixture) addRun(j *backupsv1alpha1.BackupJob) {
	f.t.Helper()
	if err := f.c.Create(context.Background(), j); err != nil {
		f.t.Fatalf("create BackupJob %s: %v", j.Name, err)
	}
}

func (f *planFixture) deleteRun(name string) {
	f.t.Helper()
	j := &backupsv1alpha1.BackupJob{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.key.Namespace}}
	if err := f.c.Delete(context.Background(), j); err != nil {
		f.t.Fatalf("delete BackupJob %s: %v", name, err)
	}
}

func condition(p *backupsv1alpha1.Plan, t string) *metav1.Condition {
	return meta.FindStatusCondition(p.Status.Conditions, t)
}

// reconcilePlan runs one reconcile and returns the result, the persisted Plan
// and the names of the BackupJobs that exist afterwards.
func reconcilePlan(t *testing.T, p *backupsv1alpha1.Plan, objs ...client.Object) (ctrl.Result, *backupsv1alpha1.Plan, []string) {
	t.Helper()
	f := newPlanFixture(t, p, objs...)
	res := f.pass()
	return res, f.plan(), f.jobs()
}

// assertHeld checks the Plan reports a held run behind the named BackupJob,
// with reason, and that it is not Ready.
func assertHeld(t *testing.T, p *backupsv1alpha1.Plan, reason, behind string) *metav1.Condition {
	t.Helper()
	held := condition(p, backupsv1alpha1.PlanConditionRunHeld)
	if held == nil || held.Status != metav1.ConditionTrue || held.Reason != reason {
		t.Fatalf("%s condition = %+v, want True/%s", backupsv1alpha1.PlanConditionRunHeld, held, reason)
	}
	if !strings.Contains(held.Message, "BackupJob "+behind+" ") {
		t.Errorf("%s message %q does not name %s", backupsv1alpha1.PlanConditionRunHeld, held.Message, behind)
	}
	if ready := condition(p, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != reason {
		t.Errorf("%s condition = %+v, want False/%s while a run is held", backupsv1alpha1.PlanConditionReady, ready, reason)
	}
	return held
}

// assertNotHeld checks the Plan reports no held run and is Ready.
func assertNotHeld(t *testing.T, p *backupsv1alpha1.Plan) {
	t.Helper()
	if held := condition(p, backupsv1alpha1.PlanConditionRunHeld); held != nil {
		t.Errorf("%s condition = %+v, want none", backupsv1alpha1.PlanConditionRunHeld, held)
	}
	if ready := condition(p, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionTrue {
		t.Errorf("%s condition = %+v, want True", backupsv1alpha1.PlanConditionReady, ready)
	}
}

// assertSkipEvents checks that exactly the named skip Events exist, each a
// Warning about the Plan.
func assertSkipEvents(t *testing.T, f *planFixture, p *backupsv1alpha1.Plan, names ...string) []eventsv1.Event {
	t.Helper()
	evs := f.events()
	got := []string{}
	for _, e := range evs {
		got = append(got, e.Name)
		if e.Type != corev1.EventTypeWarning || e.Reason != backupsv1alpha1.PlanReasonRunSkipped || e.Regarding.UID != p.UID || e.Regarding.Kind != "Plan" {
			t.Errorf("Event %s = type %q reason %q regarding %+v, want a Warning %s about the Plan", e.Name, e.Type, e.Reason, e.Regarding, backupsv1alpha1.PlanReasonRunSkipped)
		}
	}
	want := append([]string{}, names...)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("skip Events = %v, want %v", got, want)
	}
	return evs
}

// heldEvent and missedEvent name the skip Events the tests expect: one per
// BackupJob the runs were held behind, named by its UID, which planRun derives
// from its name, and one per pass for runs nothing held.
func heldEvent(p *backupsv1alpha1.Plan, job string) string {
	return planHeldEventName(p, types.UID(job+"-uid"))
}

func missedEvent(p *backupsv1alpha1.Plan, first time.Time) string {
	return planMissedEventName(p, first)
}

// conditionReason is the pattern the apiserver holds a condition reason to.
var conditionReason = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$`)

// assertReasonsValid checks every condition reason passes the apiserver's
// validation, which the fake client does not run.
func assertReasonsValid(t *testing.T, p *backupsv1alpha1.Plan) {
	t.Helper()
	for _, c := range p.Status.Conditions {
		if !conditionReason.MatchString(c.Reason) {
			t.Errorf("%s reason %q would be refused by the apiserver", c.Type, c.Reason)
		}
	}
}

// TestPlanReconciler_HoldsRunWhilePreviousRuns: under Forbid a Plan does not
// start a run while a BackupJob it created earlier has not finished, so a
// backup that takes longer than the schedule interval does not queue the next
// one behind it. A job no backup controller has started has not finished
// either.
func TestPlanReconciler_HoldsRunWhilePreviousRuns(t *testing.T) {
	for _, phase := range []backupsv1alpha1.BackupJobPhase{
		backupsv1alpha1.BackupJobPhaseEmpty,
		backupsv1alpha1.BackupJobPhasePending,
		backupsv1alpha1.BackupJobPhaseRunning,
	} {
		t.Run(string(phase), func(t *testing.T) {
			p := planHourly()
			f := newPlanFixture(t, p, planRun(p, "nightly-previous", phase, true))
			res := f.pass()
			if jobs := f.jobs(); len(jobs) != 1 {
				t.Fatalf("BackupJobs = %v, want only the unfinished one", jobs)
			}
			held := assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonPreviousRunActive, "nightly-previous")
			for _, want := range []string{"2026-01-01T12:05:00Z", "stops holding the Plan"} {
				if !strings.Contains(held.Message, want) {
					t.Errorf("%s message %q does not contain %q", backupsv1alpha1.PlanConditionRunHeld, held.Message, want)
				}
			}
			state := "phase " + string(phase)
			if phase == backupsv1alpha1.BackupJobPhaseEmpty {
				state = "no phase yet, see its Ready condition"
			}
			if !strings.Contains(held.Message, state) {
				t.Errorf("%s message %q does not say %q", backupsv1alpha1.PlanConditionRunHeld, held.Message, state)
			}
			if res.RequeueAfter != minRequeueDelay {
				t.Errorf("RequeueAfter = %s, want %s while held", res.RequeueAfter, minRequeueDelay)
			}
			if f.patches != 0 {
				t.Errorf("Plan patched %d times, want none: the controller writes only status", f.patches)
			}
		})
	}
}

// TestPlanReconciler_RunsOnceThePreviousRunFinished: the held run starts late
// once the previous run finishes inside the starting deadline, and the Plan is
// Ready again.
func TestPlanReconciler_RunsOnceThePreviousRunFinished(t *testing.T) {
	for _, phase := range []backupsv1alpha1.BackupJobPhase{backupsv1alpha1.BackupJobPhaseSucceeded, backupsv1alpha1.BackupJobPhaseFailed} {
		t.Run(string(phase), func(t *testing.T) {
			p := planHourly()
			f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
			f.pass()
			f.setPhase("nightly-previous", phase)
			f.passAt("12:04:59")
			if jobs := f.jobs(); !slices.Contains(jobs, runName(p, at("12:00:00"))) {
				t.Fatalf("BackupJobs = %v, want the held run started late", jobs)
			}
			assertNotHeld(t, f.plan())
			if got := f.lastScheduleTime(); !got.Equal(at("12:00:00")) {
				t.Errorf("lastScheduleTime = %s, want the 12:00 tick", got)
			}
			assertSkipEvents(t, f, p)
		})
	}
}

// TestPlanReconciler_OnlyItsOwnRunsHoldIt: a BackupJob the Plan does not
// control, one made by hand or by another Plan, does not hold it.
func TestPlanReconciler_OnlyItsOwnRunsHoldIt(t *testing.T) {
	p := planHourly()
	_, got, jobs := reconcilePlan(t, p, planRun(p, "manual", backupsv1alpha1.BackupJobPhaseRunning, false))
	if !slices.Contains(jobs, dueJobName(t, p)) {
		t.Fatalf("BackupJobs = %v, want the due run", jobs)
	}
	assertNotHeld(t, got)
}

// TestPlanReconciler_CurrentRunIsNotHeldByItself: the due run, once created
// and running, is the tick started, not a reason to hold it.
func TestPlanReconciler_CurrentRunIsNotHeldByItself(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, dueJobName(t, p), backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	assertNotHeld(t, f.plan())
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d, want none", f.runCreates)
	}
}

// TestPlanReconciler_HoldsBehindTheRunItCreated: the run the Plan started at
// one tick holds the next while it runs.
func TestPlanReconciler_HoldsBehindTheRunItCreated(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p)
	f.pass()
	first := runName(p, at("12:00:00"))
	f.passAt("12:01:30")
	if jobs := f.jobs(); !slices.Equal(jobs, []string{first}) {
		t.Fatalf("BackupJobs = %v, want only %s", jobs, first)
	}
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonPreviousRunActive, first)
}

// TestPlanReconciler_HoldNamesTheOldestUnfinishedRun: with several unfinished
// runs the hold names one, the oldest, ties broken by name, whatever order the
// list comes in, so passes that differ only in list order write nothing.
func TestPlanReconciler_HoldNamesTheOldestUnfinishedRun(t *testing.T) {
	for _, tc := range []struct {
		name       string
		aAge, bAge time.Duration
		wantInHold string
	}{
		{name: "oldest by creation", aAge: time.Hour, bAge: 2 * time.Hour, wantInHold: "nightly-b"},
		{name: "same second, first by name", aAge: time.Hour, bAge: time.Hour, wantInHold: "nightly-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planHourly()
			b := planRun(p, "nightly-b", backupsv1alpha1.BackupJobPhaseRunning, true)
			b.CreationTimestamp = metav1.NewTime(planTestNow.Add(-tc.bAge))
			a := planRun(p, "nightly-a", backupsv1alpha1.BackupJobPhaseRunning, true)
			a.CreationTimestamp = metav1.NewTime(planTestNow.Add(-tc.aAge))
			f := newPlanFixture(t, p, b, a)
			pass := 0
			f.listOrder = func(items []backupsv1alpha1.BackupJob) {
				if pass%2 == 1 {
					slices.Reverse(items)
				}
			}
			for pass = 0; pass < 4; pass++ {
				f.pass()
			}
			assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonPreviousRunActive, tc.wantInHold)
			if f.statusWrites != 1 {
				t.Errorf("Plan status written %d times over 4 passes that differ only in list order, want 1", f.statusWrites)
			}
		})
	}
}

// TestPlanReconciler_SkippedRunIsReported: a held run whose deadline passes
// with the previous run still unfinished is skipped: a Warning event reports
// it and the Plan keeps saying why until that run finishes. The deadline is
// exclusive.
func TestPlanReconciler_SkippedRunIsReported(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.now = at("12:05:00").Add(-time.Nanosecond)
	f.pass()
	assertSkipEvents(t, f, p)
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonPreviousRunActive, "nightly-previous")

	res := f.passAt("12:05:00")
	evs := assertSkipEvents(t, f, p, heldEvent(p, "nightly-previous"))
	for _, want := range []string{runName(p, at("12:00:00")), "nightly-previous", "2026-01-01T12:05:00Z"} {
		if !strings.Contains(evs[0].Note, want) {
			t.Errorf("Event note %q does not contain %q", evs[0].Note, want)
		}
	}
	if evs[0].ReportingController == "" || evs[0].ReportingInstance != "backup-controller-0" || evs[0].Action == "" || evs[0].EventTime.IsZero() {
		t.Errorf("Event %+v lacks a field events.k8s.io/v1 requires", evs[0])
	}
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d, want none for a skipped run", f.runCreates)
	}
	held := assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, "nightly-previous")
	if !strings.Contains(held.Message, "phase Running") {
		t.Errorf("%s message %q does not give the BackupJob's phase", backupsv1alpha1.PlanConditionRunHeld, held.Message)
	}
	if got := f.lastScheduleTime(); !got.Equal(at("12:00:00")) {
		t.Errorf("lastScheduleTime = %s, want the skipped 12:00 tick settled", got)
	}
	if want := 55 * time.Minute; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s until the next tick", res.RequeueAfter, want)
	}
}

// TestPlanReconciler_SkipsBehindOneRunAreOneEvent: runs skipped behind the
// same BackupJob are reported by one Event, so a frequent schedule behind a
// long backup does not raise a Warning a tick.
func TestPlanReconciler_SkipsBehindOneRunAreOneEvent(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	for now := at("12:00:30"); !now.After(at("12:10:30")); now = now.Add(30 * time.Second) {
		f.now = now
		f.pass()
	}
	assertSkipEvents(t, f, p, heldEvent(p, "nightly-previous"))
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d, want none while held", f.runCreates)
	}
	if got := f.lastScheduleTime(); !got.Equal(at("12:05:00")) {
		t.Errorf("lastScheduleTime = %s, want the last tick past its deadline", got)
	}
}

// TestPlanReconciler_SkipIsReportedOnce: later passes, and later skips behind
// the same run, do not report it again.
func TestPlanReconciler_SkipIsReportedOnce(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	for _, clock := range []string{"12:00:30", "12:05:01", "12:06:00", "12:30:00", "13:05:01"} {
		f.passAt(clock)
	}
	assertSkipEvents(t, f, p, heldEvent(p, "nightly-previous"))
}

// TestPlanReconciler_NewBlockerGetsItsOwnEvent: a skip behind a different
// BackupJob is reported by its own Event naming it.
func TestPlanReconciler_NewBlockerGetsItsOwnEvent(t *testing.T) {
	p := planEveryMinute()
	a := planRun(p, "nightly-a", backupsv1alpha1.BackupJobPhaseRunning, true)
	b := planRun(p, "nightly-b", backupsv1alpha1.BackupJobPhaseRunning, true)
	b.CreationTimestamp = metav1.NewTime(planTestNow.Add(-30 * time.Minute))
	f := newPlanFixture(t, p, a, b)
	f.pass()
	f.passAt("12:01:00")
	f.setPhase("nightly-a", backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("12:02:00")
	evs := assertSkipEvents(t, f, p, heldEvent(p, "nightly-a"), heldEvent(p, "nightly-b"))
	for _, e := range evs {
		want := "nightly-a"
		if e.Name == heldEvent(p, "nightly-b") {
			want = "nightly-b"
		}
		if !strings.Contains(e.Note, want) {
			t.Errorf("Event %s note %q does not name %s", e.Name, e.Note, want)
		}
	}
}

// TestPlanReconciler_SkipReportEndsWhenTheBlockerEnds: the skip is no longer
// reported once the run it was held behind finishes, is deleted, is replaced
// under the same name or reaches the hold ceiling.
func TestPlanReconciler_SkipReportEndsWhenTheBlockerEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(f *planFixture)
	}{
		{name: "finished", end: func(f *planFixture) { f.setPhase("nightly-previous", backupsv1alpha1.BackupJobPhaseFailed) }},
		{name: "deleted", end: func(f *planFixture) { f.deleteRun("nightly-previous") }},
		{name: "ceiling", end: func(f *planFixture) { f.now = planTestNow.Add(-time.Hour + planRunHoldCeiling) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planHourly()
			p.Spec.Schedule.Cron = "0 12 * * *"
			f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
			f.pass()
			f.passAt("12:05:01")
			assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, "nightly-previous")
			f.now = at("12:30:00")
			tc.end(f)
			f.pass()
			assertNotHeld(t, f.plan())
		})
	}
}

// TestPlanReconciler_SkipReportNamesItsOwnBlocker: a skip report follows the
// BackupJob the run was held behind, not a run started after the skip.
func TestPlanReconciler_SkipReportNamesItsOwnBlocker(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-a", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.passAt("12:05:01")
	b := planRun(p, "nightly-b", backupsv1alpha1.BackupJobPhaseRunning, true)
	b.CreationTimestamp = metav1.NewTime(at("12:08:00"))
	f.addRun(b)
	f.setPhase("nightly-a", backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("12:10:00")
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_LaterRunEndsTheSkipReport: once a later run starts, the
// skip before it is no longer reported, even with its blocker still running.
func TestPlanReconciler_LaterRunEndsTheSkipReport(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.passAt("12:05:01")
	f.addRun(planRun(p, runName(p, at("13:00:00")), backupsv1alpha1.BackupJobPhaseRunning, false))
	f.passAt("13:00:30")
	assertNotHeld(t, f.plan())
	if got := f.lastScheduleTime(); !got.Equal(at("13:00:00")) {
		t.Errorf("lastScheduleTime = %s, want the 13:00 tick", got)
	}
}

// TestPlanReconciler_SkipBehindTheRunItStartedIsReported: a skip behind the
// Plan's own earlier run is reported.
func TestPlanReconciler_SkipBehindTheRunItStartedIsReported(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.pass()
	f.passAt("13:00:30")
	f.passAt("13:05:01")
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, runName(p, at("12:00:00")))
}

// TestPlanReconciler_SkipSurvivesALostWriteAtTheDeadline: a pass that fails to
// write just before the deadline loses nothing: the retry after the deadline
// still decides the tick from the recorded schedule time, reports it once and
// keeps the Plan not Ready.
func TestPlanReconciler_SkipSurvivesALostWriteAtTheDeadline(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	writeErr := errors.New("apiserver unavailable")
	f.intercept(func(funcs *interceptor.Funcs) {
		funcs.SubResourceUpdate = func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			return writeErr
		}
	})
	// The pass has something to write: the run it is held behind was
	// re-created under another name.
	f.deleteRun("nightly-previous")
	f.addRun(planRun(p, "nightly-other", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.now = at("12:04:59")
	if _, err := f.reconcile(); !errors.Is(err, writeErr) {
		t.Fatalf("Reconcile at 12:04:59 = %v, want the injected write error", err)
	}
	f.restore()
	f.passAt("12:05:01")
	f.passAt("12:06:00")
	assertSkipEvents(t, f, p, heldEvent(p, "nightly-other"))
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, "nightly-other")
}

// TestPlanReconciler_SkipIsDecidedByTheFirstPassAfterTheDeadline: a tick no
// pass looked at inside its window is still decided from the recorded time,
// here behind a run that was unfinished all along.
func TestPlanReconciler_SkipIsDecidedByTheFirstPassAfterTheDeadline(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.passAt("11:58:00")
	f.passAt("12:20:00")
	assertSkipEvents(t, f, p, heldEvent(p, "nightly-previous"))
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, "nightly-previous")
}

// TestPlanReconciler_MissedRunIsReported: a tick past its deadline with no run
// and nothing holding it, because no pass got to it in time, is reported
// without naming a BackupJob, and the Plan is not held.
func TestPlanReconciler_MissedRunIsReported(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.passAt("11:58:00")
	f.passAt("12:20:00")
	evs := assertSkipEvents(t, f, p, missedEvent(p, at("12:00:00")))
	for _, want := range []string{runName(p, at("12:00:00")), "2026-01-01T12:05:00Z"} {
		if !strings.Contains(evs[0].Note, want) {
			t.Errorf("Event note %q does not contain %q", evs[0].Note, want)
		}
	}
	assertNotHeld(t, f.plan())
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d, want none for a missed run", f.runCreates)
	}
}

// TestPlanReconciler_MissedRunIsNotBlamedOnALaterRun: a tick missed before a
// BackupJob of the Plan existed is reported without naming that BackupJob,
// and the Plan is not held behind it for that tick.
func TestPlanReconciler_MissedRunIsNotBlamedOnALaterRun(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.passAt("11:58:00")
	late := planRun(p, "nightly-late", backupsv1alpha1.BackupJobPhaseRunning, true)
	late.CreationTimestamp = metav1.NewTime(at("12:10:00"))
	f.addRun(late)
	f.passAt("12:20:00")
	evs := assertSkipEvents(t, f, p, missedEvent(p, at("12:00:00")))
	if strings.Contains(evs[0].Note, "nightly-late") {
		t.Errorf("Event note %q blames a BackupJob created after the deadline", evs[0].Note)
	}
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_LateStartIsNotASkip: a held run that starts before its
// deadline is not reported as skipped, then or later.
func TestPlanReconciler_LateStartIsNotASkip(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.setPhase("nightly-previous", backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("12:04:00")
	f.passAt("12:06:00")
	assertSkipEvents(t, f, p)
	if f.runCreates != 1 {
		t.Errorf("BackupJobs created = %d, want the late run", f.runCreates)
	}
}

// TestPlanReconciler_FastScheduleStartsTheNewestTick: with several ticks
// inside one starting window, a run that starts late starts for the newest;
// the older ones are superseded, not skipped, as with a CronJob.
func TestPlanReconciler_FastScheduleStartsTheNewestTick(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.setPhase("nightly-previous", backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("12:00:45")
	if jobs, want := f.jobs(), []string{"nightly-previous", runName(p, at("12:00:00"))}; !slices.Equal(slices.Sorted(slices.Values(jobs)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("BackupJobs = %v, want only the newest tick started", jobs)
	}
	f.passAt("12:00:50")
	assertSkipEvents(t, f, p)
}

// TestPlanReconciler_StaleRunStopsHolding: a run unfinished for the hold
// ceiling no longer holds the Plan, so a driver that leaves a run unfinished
// for good costs at most a day of backups. The ceiling is exclusive.
func TestPlanReconciler_StaleRunStopsHolding(t *testing.T) {
	for _, tc := range []struct {
		name  string
		age   time.Duration
		holds bool
	}{
		{name: "just under the ceiling", age: planRunHoldCeiling - time.Second, holds: true},
		{name: "at the ceiling", age: planRunHoldCeiling},
		{name: "past the ceiling", age: planRunHoldCeiling + time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planHourly()
			stale := planRun(p, "nightly-stale", backupsv1alpha1.BackupJobPhaseRunning, true)
			stale.CreationTimestamp = metav1.NewTime(planTestNow.Add(-tc.age))
			_, got, jobs := reconcilePlan(t, p, stale)
			if tc.holds {
				assertHeld(t, got, backupsv1alpha1.PlanReasonPreviousRunActive, "nightly-stale")
				return
			}
			if !slices.Contains(jobs, dueJobName(t, p)) {
				t.Fatalf("BackupJobs = %v, want the due run", jobs)
			}
			assertNotHeld(t, got)
		})
	}
}

// TestPlanReconciler_SkipReportRechecksAtTheCeiling: a skip report ends when
// its BackupJob reaches the hold ceiling, which may come before the next tick
// or when there is none.
func TestPlanReconciler_SkipReportRechecksAtTheCeiling(t *testing.T) {
	p := planHourly()
	p.Spec.Schedule.Cron = "0 12 * * *"
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	res := f.passAt("12:05:01")
	ceiling := planTestNow.Add(-time.Hour + planRunHoldCeiling)
	if want := ceiling.Sub(f.now); res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s until the BackupJob reaches the ceiling", res.RequeueAfter, want)
	}
}

// TestPlanReconciler_ForbidChecksTheAPIServerBeforeStarting: under Forbid a
// run starts only once the apiserver confirms nothing holds it, so a run the
// cache has not seen yet still holds the next tick.
func TestPlanReconciler_ForbidChecksTheAPIServerBeforeStarting(t *testing.T) {
	p := planEveryMinute()
	p.Spec.Schedule.Cron = "*/5 * * * *"
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.setPhase("nightly-previous", backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("12:04:59")
	first := runName(p, at("12:00:00"))
	f.cacheMisses[first] = true
	f.passAt("12:05:00")
	if jobs := f.jobs(); slices.Contains(jobs, runName(p, at("12:05:00"))) {
		t.Fatalf("BackupJobs = %v, want the 12:05 run held behind %s", jobs, first)
	}
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonPreviousRunActive, first)
}

// TestPlanReconciler_DeletedRunDoesNotHold: a started run deleted before the
// next tick holds nothing, inside its starting window or after it, and is not
// created again.
func TestPlanReconciler_DeletedRunDoesNotHold(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p)
	f.pass()
	f.deleteRun(runName(p, at("12:00:00")))
	f.passAt("12:01:30")
	if jobs := f.jobs(); !slices.Equal(jobs, []string{runName(p, at("12:01:00"))}) {
		t.Errorf("BackupJobs = %v, want only the 12:01 run", jobs)
	}
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_RunSeenFinishedDoesNotHold: a started run the cache
// already shows finished holds nothing.
func TestPlanReconciler_RunSeenFinishedDoesNotHold(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p)
	f.pass()
	f.setPhase(runName(p, at("12:00:00")), backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("12:01:30")
	if jobs := f.jobs(); !slices.Contains(jobs, runName(p, at("12:01:00"))) {
		t.Errorf("BackupJobs = %v, want the 12:01 run started", jobs)
	}
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_SkipIsConfirmedAgainstTheAPIServer: a tick whose run the
// cache has not seen is not reported as skipped when the apiserver has it.
func TestPlanReconciler_SkipIsConfirmedAgainstTheAPIServer(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	due := runName(p, at("12:00:00"))
	f.addRun(planRun(p, due, backupsv1alpha1.BackupJobPhaseRunning, false))
	f.cacheMisses[due] = true
	f.passAt("12:05:01")
	assertSkipEvents(t, f, p)
	if got := f.lastScheduleTime(); !got.Equal(at("12:00:00")) {
		t.Errorf("lastScheduleTime = %s, want the 12:00 tick, started by someone else", got)
	}
}

// TestPlanReconciler_UnconfirmedSkipWaitsForTheAPIServer: a skip is not
// decided when the apiserver cannot confirm it; the error is retried.
func TestPlanReconciler_UnconfirmedSkipWaitsForTheAPIServer(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	listErr := errors.New("apiserver unavailable")
	f.apiListErr = listErr
	f.now = at("12:05:01")
	if _, err := f.reconcile(); !errors.Is(err, listErr) {
		t.Fatalf("Reconcile error = %v, want the list error", err)
	}
	assertSkipEvents(t, f, p)
	if got := f.lastScheduleTime(); !got.Equal(at("11:55:30")) {
		t.Errorf("lastScheduleTime = %s, want nothing settled", got)
	}
}

// TestPlanReconciler_ForeignRunUnderTheDueNameCountsAsStarted: a BackupJob
// under the due run's name counts as started whoever created it.
func TestPlanReconciler_ForeignRunUnderTheDueNameCountsAsStarted(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, dueJobName(t, p), backupsv1alpha1.BackupJobPhaseRunning, false))
	f.pass()
	assertNotHeld(t, f.plan())
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d, want none", f.runCreates)
	}
}

// TestPlanReconciler_CurrentRunCreatedElsewhere: a run that turns out to
// exist already, here by AlreadyExists from the apiserver, counts as started.
func TestPlanReconciler_CurrentRunCreatedElsewhere(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.intercept(func(funcs *interceptor.Funcs) {
		funcs.Create = func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			return apierrors.NewAlreadyExists(backupsv1alpha1.GroupVersion.WithResource("backupjobs").GroupResource(), obj.GetName())
		}
	})
	f.pass()
	assertNotHeld(t, f.plan())
	if got := f.lastScheduleTime(); !got.Equal(at("12:00:00")) {
		t.Errorf("lastScheduleTime = %s, want the 12:00 tick", got)
	}
}

// TestPlanReconciler_ScheduleChangeDuringAHoldIsNotASkip: a held tick the new
// schedule no longer yields is dropped, not reported as skipped.
func TestPlanReconciler_ScheduleChangeDuringAHoldIsNotASkip(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.editSpec(func(spec *backupsv1alpha1.PlanSpec) { spec.Schedule.Cron = "30 * * * *" })
	f.passAt("12:01:00")
	res := f.passAt("12:06:00")
	assertSkipEvents(t, f, p)
	assertNotHeld(t, f.plan())
	if want := 24 * time.Minute; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s until the first tick of the new schedule", res.RequeueAfter, want)
	}
}

// TestPlanReconciler_EditedScheduleDoesNotReachBack: a schedule edited after
// a long quiet spell does not report the ticks it would have had before.
func TestPlanReconciler_EditedScheduleDoesNotReachBack(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.passAt("11:50:00")
	f.editSpec(func(spec *backupsv1alpha1.PlanSpec) { spec.Schedule.Cron = "47 * * * *" })
	f.passAt("12:10:00")
	assertSkipEvents(t, f, p)
}

// TestPlanReconciler_EditedScheduleKeepsItsRecord: a schedule edit does not
// move the record back, so a tick of the new schedule before the latest
// settled tick does not start a run.
func TestPlanReconciler_EditedScheduleKeepsItsRecord(t *testing.T) {
	p := planEveryMinute()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	f.pass()
	f.editSpec(func(spec *backupsv1alpha1.PlanSpec) { spec.Schedule.Cron = "59 * * * *" })
	f.passAt("12:00:40")
	if jobs := f.jobs(); !slices.Equal(jobs, []string{runName(p, at("12:00:00"))}) {
		t.Errorf("BackupJobs = %v, want only the 12:00 run", jobs)
	}
}

// TestPlanReconciler_RestoredCronDoesNotReportTheBrokenSpell: ticks that
// fell while the schedule did not parse were never due, so restoring the
// same schedule reports none of them as skipped.
func TestPlanReconciler_RestoredCronDoesNotReportTheBrokenSpell(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.passAt("11:50:00")
	f.editSpec(func(spec *backupsv1alpha1.PlanSpec) { spec.Schedule.Cron = "not a valid cron" })
	f.passAt("11:55:00")
	f.editSpec(func(spec *backupsv1alpha1.PlanSpec) { spec.Schedule.Cron = "0 * * * *" })
	f.now = at("11:50:00").Add(24 * time.Hour)
	f.pass()
	assertSkipEvents(t, f, p)
}

// TestPlanReconciler_LongOutageIsDecidedInBoundedPasses: after a week without
// a pass a minutely Plan decides the backlog over a few bounded passes,
// reports it with one Event a pass, and starts the newest tick.
func TestPlanReconciler_LongOutageIsDecidedInBoundedPasses(t *testing.T) {
	p := planEveryMinute()
	since := metav1.NewTime(planTestNow.Add(-7 * 24 * time.Hour).Truncate(time.Minute))
	recordSchedule(p, since.Time)
	f := newPlanFixture(t, p)
	passes := 0
	for res := f.pass(); res.RequeueAfter <= time.Second; res = f.pass() {
		if res.RequeueAfter != time.Second {
			t.Fatalf("RequeueAfter = %s, want the next part of the backlog in %s", res.RequeueAfter, time.Second)
		}
		if passes++; passes > 3 {
			t.Fatalf("backlog not decided after %d passes", passes)
		}
	}
	if passes == 0 {
		t.Errorf("backlog decided in one pass, want it bounded per pass")
	}
	if evs := f.events(); len(evs) != passes+1 {
		t.Errorf("skip Events = %d, want one for each of the %d passes", len(evs), passes+1)
	}
	if jobs := f.jobs(); !slices.Equal(jobs, []string{dueJobName(t, p)}) {
		t.Errorf("BackupJobs = %v, want only the newest tick", jobs)
	}
}

// TestPlanReconciler_CappedPassStartsTheNewestTick: a pass that stops at the
// tick cap still starts the newest due tick, taken from the starting window,
// not an older one inside the cap, and does not settle the ticks it has not
// reached.
func TestPlanReconciler_CappedPassStartsTheNewestTick(t *testing.T) {
	p := planEveryMinute()
	p.Spec.Schedule.Cron = "@every 1s"
	since := metav1.NewTime(planTestNow.Add(-(maxTicksPerPass + 100) * time.Second))
	recordSchedule(p, since.Time)
	f := newPlanFixture(t, p)
	if res := f.pass(); res.RequeueAfter != time.Second {
		t.Fatalf("RequeueAfter = %s, want the backlog continued", res.RequeueAfter)
	}
	if jobs := f.jobs(); !slices.Equal(jobs, []string{runName(p, planTestNow)}) {
		t.Fatalf("BackupJobs = %v after a capped pass, want only the newest tick's run", jobs)
	}
	if got := f.lastScheduleTime(); !got.Before(planTestNow) {
		t.Errorf("lastScheduleTime = %s, want the ticks past the cap left to the next pass", got)
	}
	if ready := condition(f.plan(), backupsv1alpha1.PlanConditionReady); ready != nil && ready.Reason == backupsv1alpha1.PlanReasonNoScheduledRun {
		t.Errorf("%s condition = %+v in the middle of a backlog", backupsv1alpha1.PlanConditionReady, ready)
	}
	f.pass()
	if jobs := f.jobs(); !slices.Equal(jobs, []string{runName(p, planTestNow)}) {
		t.Errorf("BackupJobs = %v, want only the newest tick's run", jobs)
	}
}

// TestPlanReconciler_FailingReportsDoNotStopBackups: a report that keeps
// failing holds the record back, so the backlog behind it grows past the
// tick cap; the due run still starts, and the retries come at the requeue
// delay rather than every second.
func TestPlanReconciler_FailingReportsDoNotStopBackups(t *testing.T) {
	p := planEveryMinute()
	recordSchedule(p, planTestNow.Add(-7*24*time.Hour).Truncate(time.Minute))
	f := newPlanFixture(t, p)
	f.failEventCreates(errors.New("events webhook unavailable"))
	res := f.pass()
	if jobs := f.jobs(); !slices.Equal(jobs, []string{dueJobName(t, p)}) {
		t.Errorf("BackupJobs = %v, want the due run started while reports fail", jobs)
	}
	if res.RequeueAfter != minRequeueDelay {
		t.Errorf("RequeueAfter = %s, want %s while reports fail", res.RequeueAfter, minRequeueDelay)
	}
	f.setPhase(dueJobName(t, p), backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("12:05:30")
	if jobs := f.jobs(); !slices.Contains(jobs, dueJobNameAt(t, p, at("12:05:30"))) {
		t.Errorf("BackupJobs = %v, want the 12:05 run started too", jobs)
	}
}

// TestPlanReconciler_FailingSkipReportKeepsTheSchedule: while skip Events
// cannot be created the Plan retries them on a short requeue, does not settle
// the skipped tick, and still starts its next run on time.
func TestPlanReconciler_FailingSkipReportKeepsTheSchedule(t *testing.T) {
	p := planHourly()
	p.Spec.Schedule.Cron = "0,30 * * * *"
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.failEventCreates(errors.New("events unavailable"))
	f.now = at("12:05:01")
	res, err := f.reconcile()
	if err != nil {
		t.Fatalf("Reconcile error = %v, want the failed report retried on a requeue", err)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > minRequeueDelay {
		t.Errorf("RequeueAfter = %s, want at most %s", res.RequeueAfter, minRequeueDelay)
	}
	if got := f.lastScheduleTime(); !got.Equal(at("11:55:30")) {
		t.Errorf("lastScheduleTime = %s, want the unreported tick left unsettled", got)
	}
	f.setPhase("nightly-previous", backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("12:30:30")
	if jobs := f.jobs(); !slices.Contains(jobs, runName(p, at("12:30:00"))) {
		t.Errorf("BackupJobs = %v, want the 12:30 run started while reports fail", jobs)
	}
	f.restore()
	f.passAt("12:31:00")
	if evs := f.events(); len(evs) != 1 {
		t.Errorf("skip Events = %d once reports work, want 1", len(evs))
	}
	if got := f.lastScheduleTime(); !got.Equal(at("12:30:00")) {
		t.Errorf("lastScheduleTime = %s, want settled up to the 12:30 run", got)
	}
}

// failEvent makes the create of the named Event fail with err.
func (f *planFixture) failEvent(name string, err error) {
	f.intercept(func(funcs *interceptor.Funcs) {
		create := funcs.Create
		funcs.Create = func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetName() == name {
				return err
			}
			return create(ctx, cl, obj, opts...)
		}
	})
}

// TestPlanReconciler_FailingReportHoldsBackTheLaterOnes: a report that
// cannot be created holds back the reports of later ticks, so a retry that
// finds the blocker gone does not report those ticks a second time, as
// missed.
func TestPlanReconciler_FailingReportHoldsBackTheLaterOnes(t *testing.T) {
	p := planEveryMinute()
	recordSchedule(p, at("11:50:00"))
	blocker := planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true)
	blocker.CreationTimestamp = metav1.NewTime(at("11:57:30"))
	f := newPlanFixture(t, p, blocker)
	f.failEvent(missedEvent(p, at("11:51:00")), errors.New("webhook unavailable"))
	f.passAt("12:10:00")
	assertSkipEvents(t, f, p)
	if got := f.lastScheduleTime(); !got.Equal(at("11:50:00")) {
		t.Errorf("lastScheduleTime = %s, want nothing settled past the refused report", got)
	}
	f.restore()
	f.setPhase("nightly-previous", backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("12:10:30")
	// 11:53 to 11:57 count as superseded by the run created at 11:57:30,
	// so the missed ticks fall in two groups.
	assertSkipEvents(t, f, p, missedEvent(p, at("11:51:00")), missedEvent(p, at("11:58:00")))
}

// TestPlanReconciler_RefusedReportIsDropped: a report the API server
// refuses for good is dropped at once, so it does not hold the record back.
func TestPlanReconciler_RefusedReportIsDropped(t *testing.T) {
	for _, refusal := range []error{
		apierrors.NewForbidden(eventsv1.Resource("events"), "nightly", errors.New("denied")),
		apierrors.NewInvalid(eventsv1.SchemeGroupVersion.WithKind("Event").GroupKind(), "nightly", nil),
	} {
		p := planHourly()
		f := newPlanFixture(t, p)
		f.passAt("11:58:00")
		f.failEvent(missedEvent(p, at("12:00:00")), refusal)
		f.passAt("12:20:00")
		if got := f.lastScheduleTime(); !got.Equal(at("12:00:00")) {
			t.Errorf("%v: lastScheduleTime = %s, want the refused report dropped", refusal, got)
		}
	}
}

// TestPlanReconciler_TransientReportFailureAfterAnOutageIsRetried: a report
// that fails once is retried however old its ticks are.
func TestPlanReconciler_TransientReportFailureAfterAnOutageIsRetried(t *testing.T) {
	p := planHourly()
	recordSchedule(p, at("09:00:00"))
	f := newPlanFixture(t, p)
	f.failEventCreates(errors.New("events unavailable"))
	f.passAt("12:02:00")
	f.restore()
	f.passAt("12:02:30")
	assertSkipEvents(t, f, p, missedEvent(p, at("10:00:00")))
}

// TestPlanReconciler_SupersededTickIsNotReportedAfterALostWrite: a tick a
// later run superseded is not reported as skipped by a pass that finds it
// unsettled after the record of the start was lost.
func TestPlanReconciler_SupersededTickIsNotReportedAfterALostWrite(t *testing.T) {
	for _, policy := range []backupsv1alpha1.PlanConcurrencyPolicy{backupsv1alpha1.PlanConcurrencyAllow, backupsv1alpha1.PlanConcurrencyForbid} {
		t.Run(string(policy), func(t *testing.T) {
			p := planEveryMinute()
			p.Spec.ConcurrencyPolicy = policy
			recordSchedule(p, at("11:55:00"))
			f := newPlanFixture(t, p)
			f.intercept(func(funcs *interceptor.Funcs) {
				funcs.SubResourceUpdate = func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					return errors.New("apiserver unavailable")
				}
			})
			f.now = at("12:00:30")
			if _, err := f.reconcile(); err == nil {
				t.Fatalf("Reconcile succeeded, want the injected write error")
			}
			f.restore()
			f.passAt("12:01:30")
			assertSkipEvents(t, f, p)
		})
	}
}

// TestPlanReconciler_SkipIsReportedOnceDespiteALostWrite: when the status
// write after a report fails, the retry finds the Event and does not create a
// second one.
func TestPlanReconciler_SkipIsReportedOnceDespiteALostWrite(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	writeErr := errors.New("apiserver unavailable")
	f.intercept(func(funcs *interceptor.Funcs) {
		funcs.SubResourceUpdate = func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			return writeErr
		}
	})
	f.now = at("12:05:01")
	if _, err := f.reconcile(); !errors.Is(err, writeErr) {
		t.Fatalf("Reconcile error = %v, want the injected write error", err)
	}
	f.restore()
	f.passAt("12:05:30")
	assertSkipEvents(t, f, p, heldEvent(p, "nightly-previous"))
	if got := f.lastScheduleTime(); !got.Equal(at("12:00:00")) {
		t.Errorf("lastScheduleTime = %s, want the 12:00 tick settled", got)
	}
}

// TestPlanReconciler_StaleReadCreatesNoDuplicate: a pass that read an older
// Plan than the apiserver holds, as a lagging cache or a second instance
// during a leader handover would, acts under the run's deterministic name, so
// it creates nothing twice, and its status write fails.
func TestPlanReconciler_StaleReadCreatesNoDuplicate(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	stale := f.plan()
	f.passAt("12:00:30")
	f.intercept(func(funcs *interceptor.Funcs) {
		funcs.Get = func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if got, ok := obj.(*backupsv1alpha1.Plan); ok {
				stale.DeepCopyInto(got)
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		}
	})
	f.cacheMisses[dueJobName(t, p)] = true
	f.now = at("12:01:00")
	if _, err := f.reconcile(); !apierrors.IsConflict(err) {
		t.Fatalf("Reconcile error = %v, want a conflict", err)
	}
	if f.runCreates != 1 {
		t.Errorf("BackupJobs created = %d, want the one run only", f.runCreates)
	}
}

// TestPlanReconciler_InvalidCronIsNotReady: a schedule that does not parse
// shows on the Plan's Ready condition, which is what the console reads,
// clears a hold, and leaves the schedule record alone.
func TestPlanReconciler_InvalidCronIsNotReady(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.editSpec(func(spec *backupsv1alpha1.PlanSpec) { spec.Schedule.Cron = "not a valid cron" })
	f.passAt("12:01:00")
	got := f.plan()
	if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "InvalidSchedule" {
		t.Errorf("%s condition = %+v, want False/InvalidSchedule", backupsv1alpha1.PlanConditionReady, ready)
	}
	if held := condition(got, backupsv1alpha1.PlanConditionRunHeld); held != nil {
		t.Errorf("%s condition = %+v, want none with no schedule to hold", backupsv1alpha1.PlanConditionRunHeld, held)
	}
	if got.Status.LastScheduleTime == nil || !got.Status.LastScheduleTime.Time.Equal(at("11:55:30")) {
		t.Errorf("lastScheduleTime = %v, want it untouched", got.Status.LastScheduleTime)
	}
	assertReasonsValid(t, got)
}

// TestPlanReconciler_ValidCronClearsTheError: a schedule fixed after it did
// not parse clears the Error condition, and one that always parsed has none.
func TestPlanReconciler_ValidCronClearsTheError(t *testing.T) {
	_, got, _ := reconcilePlan(t, planHourly())
	if c := condition(got, backupsv1alpha1.PlanConditionError); c != nil {
		t.Errorf("%s condition = %+v, want none", backupsv1alpha1.PlanConditionError, c)
	}
	p := planHourly()
	p.Status.Conditions = []metav1.Condition{{
		Type:               backupsv1alpha1.PlanConditionError,
		Status:             metav1.ConditionTrue,
		Reason:             "InvalidCron",
		LastTransitionTime: metav1.NewTime(planTestNow.Add(-time.Hour)),
	}}
	_, got, _ = reconcilePlan(t, p)
	if c := condition(got, backupsv1alpha1.PlanConditionError); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("%s condition = %+v, want False", backupsv1alpha1.PlanConditionError, c)
	}
	assertReasonsValid(t, got)
}

// TestPlanReconciler_ScheduleWithoutTicksIsNotReady: a schedule that parses
// but never ticks starts no run, and Ready says so.
func TestPlanReconciler_ScheduleWithoutTicksIsNotReady(t *testing.T) {
	p := planHourly()
	p.Spec.Schedule.Cron = "0 0 30 2 *"
	res, got, _ := reconcilePlan(t, p)
	if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != backupsv1alpha1.PlanReasonNoScheduledRun {
		t.Errorf("%s condition = %+v, want False/%s", backupsv1alpha1.PlanConditionReady, ready, backupsv1alpha1.PlanReasonNoScheduledRun)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %s, want none", res.RequeueAfter)
	}
}

// TestPlanReconciler_CreateErrorIsRetried: a failed create of the due run is
// retried on a short requeue rather than under a backoff, shows on Ready at
// once, settles nothing, and a later pass inside the window creates it.
func TestPlanReconciler_CreateErrorIsRetried(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("admission webhook unavailable"))
	res := f.pass()
	if res.RequeueAfter <= 0 || res.RequeueAfter > minRequeueDelay {
		t.Errorf("RequeueAfter = %s, want at most %s to retry the create", res.RequeueAfter, minRequeueDelay)
	}
	got := f.plan()
	if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != backupsv1alpha1.PlanReasonRunNotCreated || !strings.Contains(ready.Message, dueJobName(t, p)) {
		t.Errorf("%s condition = %+v, want False/%s naming the run", backupsv1alpha1.PlanConditionReady, ready, backupsv1alpha1.PlanReasonRunNotCreated)
	}
	assertReasonsValid(t, got)
	if got := f.lastScheduleTime(); !got.Equal(at("11:55:30")) {
		t.Errorf("lastScheduleTime = %s, want nothing settled", got)
	}
	f.restore()
	f.passAt("12:02:00")
	if jobs := f.jobs(); !slices.Equal(jobs, []string{dueJobName(t, p)}) {
		t.Errorf("BackupJobs = %v, want the run created on retry", jobs)
	}
	assertNotHeld(t, f.plan())
	if got := f.lastScheduleTime(); !got.Equal(at("12:00:00")) {
		t.Errorf("lastScheduleTime = %s, want the 12:00 tick", got)
	}
}

// TestPlanReconciler_RunNotCreatedByItsDeadlineIsReported: a run that could
// not be created by its starting deadline is reported as missed.
func TestPlanReconciler_RunNotCreatedByItsDeadlineIsReported(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("admission webhook unavailable"))
	f.pass()
	f.passAt("12:05:01")
	assertSkipEvents(t, f, p, missedEvent(p, at("12:00:00")))
	if got := f.lastScheduleTime(); !got.Equal(at("12:00:00")) {
		t.Errorf("lastScheduleTime = %s, want the missed tick settled", got)
	}
}

// TestPlanReconciler_FailingCreateDoesNotRewriteTheStatus: a pass whose
// create fails as before writes nothing.
func TestPlanReconciler_FailingCreateDoesNotRewriteTheStatus(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("admission webhook unavailable"))
	f.pass()
	before := f.statusWrites
	f.passAt("12:01:00")
	if n := f.statusWrites - before; n != 0 {
		t.Errorf("status written %d times in a pass that changes nothing, want none", n)
	}
}

// TestPlanReconciler_StartingARunKeepsReady: a run created in the pass that
// starts it leaves a Ready Plan Ready without a transition.
func TestPlanReconciler_StartingARunKeepsReady(t *testing.T) {
	p := planHourly()
	since := metav1.NewTime(planTestNow.Add(-time.Hour))
	p.Status.Conditions = []metav1.Condition{{
		Type: backupsv1alpha1.PlanConditionReady, Status: metav1.ConditionTrue, Reason: "Scheduled",
		Message: "runs are created on schedule", LastTransitionTime: since,
	}}
	_, got, _ := reconcilePlan(t, p)
	if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionTrue || !ready.LastTransitionTime.Equal(&since) {
		t.Errorf("%s condition = %+v, want True since %s", backupsv1alpha1.PlanConditionReady, ready, since)
	}
}

// TestPlanReconciler_UnreadableRunsHoldTheRun: without the list of its runs
// the Plan cannot tell whether one is still going, so it creates nothing and
// retries.
func TestPlanReconciler_UnreadableRunsHoldTheRun(t *testing.T) {
	for _, policy := range []backupsv1alpha1.PlanConcurrencyPolicy{backupsv1alpha1.PlanConcurrencyAllow, backupsv1alpha1.PlanConcurrencyForbid} {
		t.Run(string(policy), func(t *testing.T) {
			p := planHourly()
			p.Spec.ConcurrencyPolicy = policy
			f := newPlanFixture(t, p)
			listErr := errors.New("cache not synced")
			f.cacheListErr = listErr
			if _, err := f.reconcile(); !errors.Is(err, listErr) {
				t.Fatalf("Reconcile error = %v, want the list error", err)
			}
			if f.runCreates != 0 {
				t.Errorf("BackupJobs created = %d, want none", f.runCreates)
			}
		})
	}
}

// TestPlanReconciler_HoldRechecksAtTheDeadline: a hold close to its deadline
// is rechecked just after it, and with several ticks held, just after the
// oldest one's.
func TestPlanReconciler_HoldRechecksAtTheDeadline(t *testing.T) {
	for _, tc := range []struct {
		plan  func() *backupsv1alpha1.Plan
		clock string
		want  time.Duration
	}{
		{plan: planHourly, clock: "12:04:45", want: 16 * time.Second},
		{plan: planEveryMinute, clock: "12:00:59", want: 2 * time.Second},
	} {
		p := tc.plan()
		f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
		if res := f.passAt(tc.clock); res.RequeueAfter != tc.want {
			t.Errorf("%s at %s: RequeueAfter = %s, want %s", p.Spec.Schedule.Cron, tc.clock, res.RequeueAfter, tc.want)
		}
	}
}

// TestPlanReconciler_TicksInTheZoneOfTheClock: the recorded schedule time
// reads back in the local zone, and the ticks after it are still taken in
// the zone of the clock the Plan decides by.
func TestPlanReconciler_TicksInTheZoneOfTheClock(t *testing.T) {
	zone := time.FixedZone("UTC+05:45", 5*3600+45*60)
	p := planHourly()
	p.Spec.Schedule.Cron = "0 12 * * *"
	f := newPlanFixture(t, p)
	f.now = time.Date(2026, 1, 1, 12, 0, 30, 0, zone)
	f.pass()
	f.now = time.Date(2026, 1, 1, 12, 30, 0, 0, zone)
	res := f.pass()
	if want := 23*time.Hour + 30*time.Minute; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s until 12:00 tomorrow in the clock's zone", res.RequeueAfter, want)
	}
	if f.runCreates != 1 {
		t.Errorf("BackupJobs created = %d, want 1", f.runCreates)
	}
}

// TestPlanReconciler_AllowStartsBesideAnUnfinishedRun: a Plan that allows
// overlapping runs, as one without a policy does, starts a due run while an
// earlier one is unfinished, reading no uncached list for it.
func TestPlanReconciler_AllowStartsBesideAnUnfinishedRun(t *testing.T) {
	for _, policy := range []backupsv1alpha1.PlanConcurrencyPolicy{"", backupsv1alpha1.PlanConcurrencyAllow} {
		t.Run(string(policy), func(t *testing.T) {
			p := planHourly()
			p.Spec.ConcurrencyPolicy = policy
			f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
			f.pass()
			if jobs := f.jobs(); !slices.Contains(jobs, dueJobName(t, p)) {
				t.Fatalf("BackupJobs = %v, want the due run started beside nightly-previous", jobs)
			}
			assertNotHeld(t, f.plan())
			if f.apiLists != 0 {
				t.Errorf("uncached BackupJob lists = %d, want none", f.apiLists)
			}
		})
	}
}

// TestPlanReconciler_SwitchingToAllowReleasesAHold: a hold, and a skip report
// that says the next run is held as well, end as soon as the Plan allows
// overlapping runs.
func TestPlanReconciler_SwitchingToAllowReleasesAHold(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.editSpec(func(spec *backupsv1alpha1.PlanSpec) { spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow })
	f.passAt("12:01:00")
	if jobs := f.jobs(); !slices.Contains(jobs, dueJobName(t, p)) {
		t.Fatalf("BackupJobs = %v, want the held run started", jobs)
	}
	assertNotHeld(t, f.plan())

	p = planHourly()
	f = newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.passAt("12:05:01")
	f.editSpec(func(spec *backupsv1alpha1.PlanSpec) { spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow })
	f.passAt("12:10:00")
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_AllowSkipBlamesNoOtherRun: under Allow nothing holds a
// run, so a run that could not be created is not reported as held behind an
// unfinished one.
func TestPlanReconciler_AllowSkipBlamesNoOtherRun(t *testing.T) {
	p := planHourly()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.failRunCreates(errors.New("quota exceeded"))
	f.pass()
	f.passAt("12:05:01")
	assertSkipEvents(t, f, p, missedEvent(p, at("12:00:00")))
	assertNotHeld := func() {
		if held := condition(f.plan(), backupsv1alpha1.PlanConditionRunHeld); held != nil {
			t.Errorf("%s condition = %+v, want none under Allow", backupsv1alpha1.PlanConditionRunHeld, held)
		}
	}
	assertNotHeld()
}

// TestPlanReconciler_RunsThatCannotBeCreatedKeepReadyFalse: with every
// create failing, a minutely Plan never reports Ready, and never holds a
// tick behind a run that does not exist.
func TestPlanReconciler_RunsThatCannotBeCreatedKeepReadyFalse(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("quota exceeded"))
	for now := at("12:00:30"); !now.After(at("12:15:00")); now = now.Add(30 * time.Second) {
		f.now = now
		f.pass()
		got := f.plan()
		if held := condition(got, backupsv1alpha1.PlanConditionRunHeld); held != nil {
			t.Fatalf("at %s %s = %+v, want none: no BackupJob exists to hold the Plan", now.Format(time.TimeOnly), backupsv1alpha1.PlanConditionRunHeld, held)
		}
		if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionFalse {
			t.Fatalf("at %s %s = %+v, want False", now.Format(time.TimeOnly), backupsv1alpha1.PlanConditionReady, ready)
		}
	}
}

// TestPlanReconciler_FailingReportKeepsAnEarlierRecheck: a failing report
// does not postpone a recheck due sooner, such as a held tick's deadline.
func TestPlanReconciler_FailingReportKeepsAnEarlierRecheck(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.failEventCreates(errors.New("events unavailable"))
	if res := f.passAt("12:01:50"); res.RequeueAfter != 11*time.Second {
		t.Errorf("RequeueAfter = %s, want %s, just after the oldest held tick's deadline", res.RequeueAfter, 11*time.Second)
	}
}

// TestPlanReconciler_InvalidCronWritesOnce: an unparsable schedule's status
// is written once, not on every pass.
func TestPlanReconciler_InvalidCronWritesOnce(t *testing.T) {
	p := planHourly()
	p.Spec.Schedule.Cron = "not a valid cron"
	f := newPlanFixture(t, p)
	f.pass()
	f.passAt("12:01:00")
	if f.statusWrites != 1 {
		t.Errorf("status written %d times, want 1", f.statusWrites)
	}
}

// TestPlanReconciler_SkipEventNamesFitTheAPI: an Event name stays a DNS
// subdomain for the longest Plan name, and a held Event is named by a short
// part of the BackupJob's UID.
func TestPlanReconciler_SkipEventNamesFitTheAPI(t *testing.T) {
	p := planHourly()
	p.Name = strings.Repeat("a", 250) + "-x"
	for _, name := range []string{
		planHeldEventName(p, "0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9"),
		planMissedEventName(p, at("12:00:00")),
	} {
		if errs := validation.IsDNS1123Subdomain(name); len(errs) != 0 {
			t.Errorf("Event name %q: %v", name, errs)
		}
	}
	p.Name = "nightly"
	if got, want := planHeldEventName(p, "0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9"), "nightly.h0a1b2c3d4e5f"; got != want {
		t.Errorf("held Event name = %q, want %q", got, want)
	}
}

// TestPlanReconciler_MissedRunAfterAStartedOne: a run missed right after one
// that started in the same pass is reported on its own.
func TestPlanReconciler_MissedRunAfterAStartedOne(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.passAt("10:58:00")
	f.addRun(planRun(p, runName(p, at("11:00:00")), backupsv1alpha1.BackupJobPhaseSucceeded, false))
	f.passAt("12:20:00")
	assertSkipEvents(t, f, p, missedEvent(p, at("12:00:00")))
}

// TestPlanReconciler_BacklogEventCountsItsRuns: the Event of a backlog of
// missed runs says how many there were.
func TestPlanReconciler_BacklogEventCountsItsRuns(t *testing.T) {
	p := planHourly()
	recordSchedule(p, at("08:30:00"))
	f := newPlanFixture(t, p)
	f.passAt("12:20:00")
	evs := assertSkipEvents(t, f, p, missedEvent(p, at("09:00:00")))
	if !strings.Contains(evs[0].Note, "4 runs scheduled from 2026-01-01T09:00:00Z to 2026-01-01T12:00:00Z") {
		t.Errorf("Event note %q does not count the 4 runs", evs[0].Note)
	}
}

// TestPlanReconciler_SkipReportWithoutANextTickRechecksAtTheCeiling: a skip
// report under a schedule with no next tick is rechecked when its BackupJob
// reaches the hold ceiling.
func TestPlanReconciler_SkipReportWithoutANextTickRechecksAtTheCeiling(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.passAt("12:05:01")
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, "nightly-previous")
	p.Generation = f.plan().Generation
	f.editSpec(func(spec *backupsv1alpha1.PlanSpec) { spec.Schedule.Cron = "0 0 30 2 *" })
	res := f.passAt("12:10:00")
	if want := planTestNow.Add(-time.Hour + planRunHoldCeiling).Sub(f.now); res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s until the BackupJob reaches the ceiling", res.RequeueAfter, want)
	}
}

// TestPlanReconciler_SkipReportFollowsTheBlockersPhase: a skip report kept
// over later passes describes the BackupJob as it stands now.
func TestPlanReconciler_SkipReportFollowsTheBlockersPhase(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhasePending, true))
	f.pass()
	f.passAt("12:05:01")
	f.setPhase("nightly-previous", backupsv1alpha1.BackupJobPhaseRunning)
	f.passAt("12:10:00")
	held := assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, "nightly-previous")
	if !strings.Contains(held.Message, "phase Running") {
		t.Errorf("%s message %q does not give the BackupJob's phase now", backupsv1alpha1.PlanConditionRunHeld, held.Message)
	}
}

// TestPlanReconciler_EditedScheduleDoesNotReopenSettledTicks: a spec edit
// does not move the record back over ticks already settled, even when the
// run that settled them is gone.
func TestPlanReconciler_EditedScheduleDoesNotReopenSettledTicks(t *testing.T) {
	p := planEveryMinute()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	f.pass()
	f.deleteRun(runName(p, at("12:00:00")))
	f.editSpec(func(spec *backupsv1alpha1.PlanSpec) { spec.Schedule.Cron = "59 * * * *" })
	f.passAt("12:00:40")
	if jobs := f.jobs(); len(jobs) != 0 {
		t.Errorf("BackupJobs = %v, want none for a tick before the record", jobs)
	}
}

// TestPlanReconciler_SkipReportCarriesOverWithoutItsWording: a skip report
// carries over from the condition's reason and transition time, so it holds
// whatever the wording of the message an earlier release wrote.
func TestPlanReconciler_SkipReportCarriesOverWithoutItsWording(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.passAt("12:05:01")
	got := f.plan()
	held := meta.FindStatusCondition(got.Status.Conditions, backupsv1alpha1.PlanConditionRunHeld)
	held.Message = "worded differently"
	if err := f.c.Status().Update(context.Background(), got); err != nil {
		t.Fatalf("reword the condition: %v", err)
	}
	f.passAt("12:10:00")
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, "nightly-previous")
}

// TestPlanReconciler_ErrorsAreReturned: a Plan that cannot be read, and a
// status write that fails, valid schedule or not, are retried.
func TestPlanReconciler_ErrorsAreReturned(t *testing.T) {
	apiErr := errors.New("apiserver unavailable")
	for name, setup := range map[string]func(p *backupsv1alpha1.Plan, funcs *interceptor.Funcs){
		"get": func(p *backupsv1alpha1.Plan, funcs *interceptor.Funcs) {
			funcs.Get = func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return apiErr
			}
		},
		"status write": func(p *backupsv1alpha1.Plan, funcs *interceptor.Funcs) {
			funcs.SubResourceUpdate = func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return apiErr
			}
		},
		"invalid cron status write": func(p *backupsv1alpha1.Plan, funcs *interceptor.Funcs) {
			p.Spec.Schedule.Cron = "not a valid cron"
			funcs.SubResourceUpdate = func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return apiErr
			}
		},
	} {
		p := planHourly()
		var funcs interceptor.Funcs
		setup(p, &funcs)
		f := newPlanFixture(t, p)
		f.intercept(func(fs *interceptor.Funcs) {
			if funcs.Get != nil {
				fs.Get = funcs.Get
			}
			if funcs.SubResourceUpdate != nil {
				fs.SubResourceUpdate = funcs.SubResourceUpdate
			}
		})
		if _, err := f.reconcile(); !errors.Is(err, apiErr) {
			t.Errorf("%s: Reconcile error = %v, want %v", name, err, apiErr)
		}
	}
}

// TestPlanReconciler_RequeuesUntilTheNextTick: a pass with nothing left to do,
// before a tick or after creating its run, waits exactly until the next tick
// on the clock it decided by.
func TestPlanReconciler_RequeuesUntilTheNextTick(t *testing.T) {
	for cron, want := range map[string]time.Duration{
		"0 13 * * *": 59*time.Minute + 30*time.Second,
		"0 * * * *":  59*time.Minute + 30*time.Second,
	} {
		p := planHourly()
		p.Spec.Schedule.Cron = cron
		if res, _, _ := reconcilePlan(t, p); res.RequeueAfter != want {
			t.Errorf("%s: RequeueAfter = %s, want %s", cron, res.RequeueAfter, want)
		}
	}
}

// TestPlanReconciler_RecordStartsFromTheWindow: a Plan with no record, new or
// from before the record existed, or with a record no pass of this controller
// left, decides only the ticks still inside their starting window.
func TestPlanReconciler_RecordStartsFromTheWindow(t *testing.T) {
	for name, setup := range map[string]func(p *backupsv1alpha1.Plan){
		"no record": func(p *backupsv1alpha1.Plan) {},
		"earlier controller": func(p *backupsv1alpha1.Plan) {
			p.Status.Conditions = []metav1.Condition{{
				Type: backupsv1alpha1.PlanConditionError, Status: metav1.ConditionFalse, Reason: "ValidCron",
				LastTransitionTime: metav1.NewTime(planTestNow.Add(-48 * time.Hour)),
			}}
		},
		"record without Ready": func(p *backupsv1alpha1.Plan) {
			since := metav1.NewTime(at("08:00:00"))
			p.Status.LastScheduleTime = &since
		},
	} {
		p := planHourly()
		setup(p)
		f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
		res := f.passAt("12:20:00")
		if evs := f.events(); len(evs) != 0 {
			t.Errorf("%s: skip Events = %d, want none", name, len(evs))
		}
		assertNotHeld(t, f.plan())
		if got := f.lastScheduleTime(); !got.Equal(at("12:15:00")) {
			t.Errorf("%s: lastScheduleTime = %s, want the start of the starting window", name, got)
		}
		if want := 40 * time.Minute; res.RequeueAfter != want {
			t.Errorf("%s: RequeueAfter = %s, want %s", name, res.RequeueAfter, want)
		}
	}
}

// TestPlanReconciler_CappedPassKeepsTheStartedRun: a pass still capped after
// the due run started holds no tick behind that run and creates nothing more.
func TestPlanReconciler_CappedPassKeepsTheStartedRun(t *testing.T) {
	p := planEveryMinute()
	p.Spec.Schedule.Cron = "@every 1s"
	recordSchedule(p, planTestNow.Add(-(2*maxTicksPerPass+100)*time.Second))
	f := newPlanFixture(t, p)
	f.pass()
	before := f.runCreates
	if res := f.pass(); res.RequeueAfter != time.Second {
		t.Fatalf("RequeueAfter = %s, want the backlog continued", res.RequeueAfter)
	}
	assertNotHeld(t, f.plan())
	if f.runCreates != before {
		t.Errorf("BackupJobs created = %d more, want none", f.runCreates-before)
	}
}
