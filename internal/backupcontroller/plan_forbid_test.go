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

func (f *planFixture) schedule() *backupsv1alpha1.PlanScheduleStatus {
	f.t.Helper()
	s := f.plan().Status.Schedule
	if s == nil {
		f.t.Fatalf("status.schedule is unset")
	}
	return s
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
	if ready := condition(p, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != backupsv1alpha1.PlanConditionRunHeld {
		t.Errorf("%s condition = %+v, want False/%s while a run is held", backupsv1alpha1.PlanConditionReady, ready, backupsv1alpha1.PlanConditionRunHeld)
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

// assertSkipEvents checks that exactly the skip Events for the given first
// ticks exist, each a Warning about the Plan.
func assertSkipEvents(t *testing.T, f *planFixture, p *backupsv1alpha1.Plan, firstTicks ...time.Time) []eventsv1.Event {
	t.Helper()
	evs := f.events()
	got := []string{}
	for _, e := range evs {
		got = append(got, e.Name)
		if e.Type != corev1.EventTypeWarning || e.Reason != backupsv1alpha1.PlanReasonRunSkipped || e.Regarding.UID != p.UID || e.Regarding.Kind != "Plan" {
			t.Errorf("Event %s = type %q reason %q regarding %+v, want a Warning %s about the Plan", e.Name, e.Type, e.Reason, e.Regarding, backupsv1alpha1.PlanReasonRunSkipped)
		}
	}
	want := []string{}
	for _, tick := range firstTicks {
		want = append(want, planSkipEventName(p, tick))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("skip Events = %v, want %v", got, want)
	}
	return evs
}

// TestPlanReconciler_HoldsRunWhilePreviousRuns: a Plan does not start a run
// while a BackupJob it created earlier has not finished, so a backup that
// takes longer than the schedule interval does not queue the next one behind
// it. A job no backup controller has started has not finished either.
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
			if !strings.Contains(held.Message, "2026-01-01T12:05:00Z") {
				t.Errorf("%s message %q does not name the starting deadline", backupsv1alpha1.PlanConditionRunHeld, held.Message)
			}
			if !strings.Contains(held.Message, "stops holding the Plan") {
				t.Errorf("%s message %q does not name the hold ceiling", backupsv1alpha1.PlanConditionRunHeld, held.Message)
			}
			if phase != backupsv1alpha1.BackupJobPhaseEmpty && !strings.Contains(held.Message, "phase "+string(phase)) {
				t.Errorf("%s message %q does not give the run's phase", backupsv1alpha1.PlanConditionRunHeld, held.Message)
			}
			if res.RequeueAfter != minRequeueDelay {
				t.Errorf("RequeueAfter = %s, want %s while held", res.RequeueAfter, minRequeueDelay)
			}
			if f.patches != 0 {
				t.Errorf("Plan patched %d times, want none: the schedule record is status", f.patches)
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
			if s := f.schedule(); s.LastStartedTime == nil || !s.LastStartedTime.Time.Equal(at("12:00:00")) {
				t.Errorf("lastStartedTime = %v, want the 12:00 tick", s.LastStartedTime)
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
// with the previous run still unfinished is skipped: the status records it,
// one Warning event reports it, and the Plan keeps saying why until that run
// finishes. The deadline is exclusive.
func TestPlanReconciler_SkippedRunIsReported(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.now = at("12:05:00").Add(-time.Nanosecond)
	f.pass()
	assertSkipEvents(t, f, p)
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonPreviousRunActive, "nightly-previous")

	res := f.passAt("12:05:00")
	evs := assertSkipEvents(t, f, p, at("12:00:00"))
	if note := evs[0].Note; !strings.Contains(note, runName(p, at("12:00:00"))) || !strings.Contains(note, "nightly-previous") || !strings.Contains(note, "2026-01-01T12:05:00Z") {
		t.Errorf("Event note %q does not name the skipped run, the BackupJob it was held behind and the deadline", note)
	}
	if evs[0].ReportingController == "" || evs[0].ReportingInstance != "backup-controller-0" || evs[0].Action == "" || evs[0].EventTime.IsZero() {
		t.Errorf("Event %+v lacks a field events.k8s.io/v1 requires", evs[0])
	}
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d, want none for a skipped run", f.runCreates)
	}
	got := f.plan()
	held := assertHeld(t, got, backupsv1alpha1.PlanReasonRunSkipped, "nightly-previous")
	if !strings.Contains(held.Message, "2026-01-01T12:00:00Z") {
		t.Errorf("%s message %q does not name the skipped tick", backupsv1alpha1.PlanConditionRunHeld, held.Message)
	}
	skip := got.Status.Schedule.LastSkip
	if skip == nil || skip.Count != 1 || !skip.FirstTime.Time.Equal(at("12:00:00")) || skip.BackupJob == nil || skip.BackupJob.Name != "nightly-previous" || skip.BackupJob.UID != "nightly-previous-uid" {
		t.Errorf("lastSkip = %+v, want one skip at 12:00 behind nightly-previous", skip)
	}
	if n := len(got.Status.Schedule.PendingReports); n != 0 {
		t.Errorf("pendingReports = %d entries, want none once the Event exists", n)
	}
	if want := 55 * time.Minute; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s until the next tick", res.RequeueAfter, want)
	}
}

// TestPlanReconciler_SkipIsReportedOnce: later passes do not report the same
// skip again.
func TestPlanReconciler_SkipIsReportedOnce(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	for _, clock := range []string{"12:00:30", "12:05:01", "12:06:00", "12:30:00"} {
		f.passAt(clock)
	}
	assertSkipEvents(t, f, p, at("12:00:00"))
	if c := f.schedule().LastSkip.Count; c != 1 {
		t.Errorf("lastSkip.count = %d, want 1", c)
	}
}

// TestPlanReconciler_SkipsInARowAreOneSeries: runs skipped one after another
// behind the same BackupJob are one series, counted in the status and
// reported by one Event, so a minutely schedule behind a long backup does not
// raise a Warning a minute.
func TestPlanReconciler_SkipsInARowAreOneSeries(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	for now := at("12:00:30"); !now.After(at("12:10:30")); now = now.Add(30 * time.Second) {
		f.now = now
		f.pass()
	}
	assertSkipEvents(t, f, p, at("11:56:00"))
	skip := f.schedule().LastSkip
	// 11:56 to 12:05: every tick whose deadline passed by 12:10:30.
	if skip.Count != 10 || !skip.LastTime.Time.Equal(at("12:05:00")) {
		t.Errorf("lastSkip = %+v, want 10 skips from 11:56 to 12:05", skip)
	}
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d, want none while held", f.runCreates)
	}
}

// TestPlanReconciler_NewBlockerStartsANewSeries: a skip behind a different
// BackupJob is a new series with its own Event naming it.
func TestPlanReconciler_NewBlockerStartsANewSeries(t *testing.T) {
	p := planEveryMinute()
	a := planRun(p, "nightly-a", backupsv1alpha1.BackupJobPhaseRunning, true)
	b := planRun(p, "nightly-b", backupsv1alpha1.BackupJobPhaseRunning, true)
	b.CreationTimestamp = metav1.NewTime(planTestNow.Add(-30 * time.Minute))
	f := newPlanFixture(t, p, a, b)
	f.pass()
	f.passAt("12:01:00")
	f.setPhase("nightly-a", backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("12:02:00")
	evs := assertSkipEvents(t, f, p, at("11:56:00"), at("11:57:00"))
	for _, e := range evs {
		want := "nightly-a"
		if e.Name == planSkipEventName(p, at("11:57:00")) {
			want = "nightly-b"
		}
		if !strings.Contains(e.Note, want) {
			t.Errorf("Event %s note %q does not name %s", e.Name, e.Note, want)
		}
	}
}

// TestPlanReconciler_SkipReportEndsWhenTheBlockerEnds: the skip is no longer
// reported once the run it was held behind finishes, is deleted or reaches the
// hold ceiling; the status keeps the record.
func TestPlanReconciler_SkipReportEndsWhenTheBlockerEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(f *planFixture)
	}{
		{name: "finished", end: func(f *planFixture) { f.setPhase("nightly-previous", backupsv1alpha1.BackupJobPhaseFailed) }},
		{name: "deleted", end: func(f *planFixture) { f.deleteRun("nightly-previous") }},
		{name: "ceiling", end: func(f *planFixture) { f.now = planTestNow.Add(-time.Hour + planRunHoldCeiling) }},
		{name: "replaced", end: func(f *planFixture) {
			f.deleteRun("nightly-previous")
			again := planRun(planEveryMinute(), "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true)
			again.UID = "another-uid"
			f.addRun(again)
		}},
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
			if f.schedule().LastSkip == nil {
				t.Errorf("lastSkip cleared, want the record kept")
			}
		})
	}
}

// TestPlanReconciler_SkipReportNamesItsOwnBlocker: a skip report follows the
// BackupJob the run was held behind, not whichever run is unfinished later.
func TestPlanReconciler_SkipReportNamesItsOwnBlocker(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-a", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.passAt("12:05:01")
	f.addRun(planRun(p, "nightly-b", backupsv1alpha1.BackupJobPhaseRunning, true))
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
	if s := f.schedule(); s.LastStartedTime == nil || !s.LastStartedTime.Time.Equal(at("13:00:00")) {
		t.Errorf("lastStartedTime = %v, want the 13:00 tick", s.LastStartedTime)
	}
}

// TestPlanReconciler_SkipSurvivesALostWriteAtTheDeadline: a pass that fails to
// write just before the deadline loses nothing: the retry after the deadline
// still decides the tick from the recorded schedule state, reports it once and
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
	assertSkipEvents(t, f, p, at("12:00:00"))
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, "nightly-other")
}

// TestPlanReconciler_SkipIsDecidedByTheFirstPassAfterTheDeadline: a tick no
// pass looked at inside its window is still decided from the recorded state,
// here behind a run that was unfinished all along.
func TestPlanReconciler_SkipIsDecidedByTheFirstPassAfterTheDeadline(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.passAt("11:58:00")
	f.passAt("12:20:00")
	assertSkipEvents(t, f, p, at("12:00:00"))
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, "nightly-previous")
}

// TestPlanReconciler_MissedRunIsReported: a tick past its deadline with no run
// and nothing unfinished, because no pass got to it in time, is reported
// without naming a BackupJob, and the Plan is not held.
func TestPlanReconciler_MissedRunIsReported(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.passAt("11:58:00")
	f.passAt("12:20:00")
	evs := assertSkipEvents(t, f, p, at("12:00:00"))
	if !strings.Contains(evs[0].Note, runName(p, at("12:00:00"))) || !strings.Contains(evs[0].Note, "2026-01-01T12:05:00Z") {
		t.Errorf("Event note %q does not name the skipped run and its deadline", evs[0].Note)
	}
	if skip := f.schedule().LastSkip; skip == nil || skip.BackupJob != nil {
		t.Errorf("lastSkip = %+v, want a skip behind no BackupJob", skip)
	}
	assertNotHeld(t, f.plan())
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d, want none for a missed run", f.runCreates)
	}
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

// TestPlanReconciler_SubMinuteTicksShareARun: ticks that map to one run name
// are one run, so an @every schedule under a minute does not count a skip
// twice.
func TestPlanReconciler_SubMinuteTicksShareARun(t *testing.T) {
	p := planEveryMinute()
	p.Spec.Schedule.Cron = "@every 30s"
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.passAt("12:08:30")
	skip := f.schedule().LastSkip
	if skip == nil {
		t.Fatalf("lastSkip unset, want the skips behind nightly-previous")
	}
	if minutes := int32(skip.LastTime.Sub(skip.FirstTime.Time)/time.Minute) + 1; skip.Count != minutes {
		t.Errorf("lastSkip = %+v counts %d skips over %d run names", skip, skip.Count, minutes)
	}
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
// its BackupJob reaches the hold ceiling, which may come before the next tick.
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

// TestPlanReconciler_StartedRunHoldsBeforeTheCacheSeesIt: the run a pass
// started holds the next tick even while the cache has not seen it yet,
// because the status records the start.
func TestPlanReconciler_StartedRunHoldsBeforeTheCacheSeesIt(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p)
	f.pass()
	first := runName(p, at("12:00:00"))
	f.cacheMisses[first] = true
	f.passAt("12:01:30")
	if jobs := f.jobs(); !slices.Equal(jobs, []string{first}) {
		t.Fatalf("BackupJobs = %v, want only %s", jobs, first)
	}
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonPreviousRunActive, first)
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
	if s := f.schedule(); s.LastStartedTime == nil || !s.LastStartedTime.Time.Equal(at("12:00:00")) {
		t.Errorf("lastStartedTime = %v, want the 12:00 tick, started by someone else", s.LastStartedTime)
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
	if s := f.schedule(); s.PendingRunTime != nil || s.LastStartedTime == nil {
		t.Errorf("status.schedule = %+v, want the run started and nothing pending", s)
	}
}

// TestPlanReconciler_ScheduleChangeDuringAHoldIsNotASkip: a held tick the new
// schedule no longer yields is dropped, not reported as skipped.
func TestPlanReconciler_ScheduleChangeDuringAHoldIsNotASkip(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	changed := f.plan()
	changed.Spec.Schedule.Cron = "30 * * * *"
	if err := f.c.Update(context.Background(), changed); err != nil {
		t.Fatalf("update the schedule: %v", err)
	}
	f.passAt("12:01:00")
	res := f.passAt("12:06:00")
	assertSkipEvents(t, f, p)
	assertNotHeld(t, f.plan())
	if want := 24 * time.Minute; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s until the first tick of the new schedule", res.RequeueAfter, want)
	}
	if s := f.schedule(); s.Cron != "30 * * * *" {
		t.Errorf("status.schedule.cron = %q, want the new schedule", s.Cron)
	}
}

// TestPlanReconciler_NoReportForTicksBeforeTheRecord: a Plan with no schedule
// record yet, a new one or one from before the record existed, decides only
// the ticks still inside their starting window.
func TestPlanReconciler_NoReportForTicksBeforeTheRecord(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	res := f.passAt("12:30:00")
	assertSkipEvents(t, f, p)
	assertNotHeld(t, f.plan())
	if s := f.schedule(); s.Cron != p.Spec.Schedule.Cron || !s.LastScheduleTime.Time.Equal(at("12:25:00")) {
		t.Errorf("status.schedule = %+v, want it recorded from the start of the starting window", s)
	}
	if want := 30 * time.Minute; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, want)
	}
}

// TestPlanReconciler_LongOutageIsDecidedInBoundedPasses: after a week without
// a pass a minutely Plan decides the backlog over a few passes, each bounded,
// reports it as one series, and starts the newest tick.
func TestPlanReconciler_LongOutageIsDecidedInBoundedPasses(t *testing.T) {
	p := planEveryMinute()
	p.Status.Schedule = &backupsv1alpha1.PlanScheduleStatus{
		Cron:             p.Spec.Schedule.Cron,
		LastScheduleTime: metav1.NewTime(planTestNow.Add(-7 * 24 * time.Hour).Truncate(time.Minute)),
	}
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
	assertSkipEvents(t, f, p, at("12:01:00").Add(-7*24*time.Hour))
	// A week of minutes, less the five still inside the starting window.
	if c := f.schedule().LastSkip.Count; c != 7*24*60-5 {
		t.Errorf("lastSkip.count = %d, want %d", c, 7*24*60-5)
	}
	if jobs := f.jobs(); !slices.Equal(jobs, []string{dueJobName(t, p)}) {
		t.Errorf("BackupJobs = %v, want only the newest tick", jobs)
	}
}

// TestPlanReconciler_SkipReportIsRetried: an Event that cannot be created is
// kept pending in the status and created by a later pass, once.
func TestPlanReconciler_SkipReportIsRetried(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	eventErr := errors.New("events unavailable")
	f.failEventCreates(eventErr)
	f.now = at("12:05:01")
	res, err := f.reconcile()
	if err != nil {
		t.Fatalf("Reconcile error = %v, want the failed report retried on schedule, not by backoff", err)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > minRequeueDelay {
		t.Errorf("RequeueAfter = %s, want at most %s to retry the report", res.RequeueAfter, minRequeueDelay)
	}
	if n := len(f.schedule().PendingReports); n != 1 {
		t.Fatalf("pendingReports = %d entries, want the skip kept for a retry", n)
	}
	f.restore()
	f.passAt("12:05:30")
	f.passAt("12:06:00")
	assertSkipEvents(t, f, p, at("12:00:00"))
	if n := len(f.schedule().PendingReports); n != 0 {
		t.Errorf("pendingReports = %d entries, want none once the Event exists", n)
	}
}

// TestPlanReconciler_SkipIsReportedOnceDespiteALostAck: when the status write
// that clears a pending report fails after its Event was created, the retry
// finds the Event and does not create a second one.
func TestPlanReconciler_SkipIsReportedOnceDespiteALostAck(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	writeErr := errors.New("apiserver unavailable")
	f.intercept(func(funcs *interceptor.Funcs) {
		update := funcs.SubResourceUpdate
		funcs.SubResourceUpdate = func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if p, ok := obj.(*backupsv1alpha1.Plan); ok && p.Status.Schedule != nil && p.Status.Schedule.LastSkip != nil && len(p.Status.Schedule.PendingReports) == 0 {
				return writeErr
			}
			return update(ctx, cl, sub, obj, opts...)
		}
	})
	f.now = at("12:05:01")
	if _, err := f.reconcile(); !errors.Is(err, writeErr) {
		t.Fatalf("Reconcile error = %v, want the injected ack error", err)
	}
	assertSkipEvents(t, f, p, at("12:00:00"))
	f.restore()
	f.passAt("12:05:30")
	assertSkipEvents(t, f, p, at("12:00:00"))
	if n := len(f.schedule().PendingReports); n != 0 {
		t.Errorf("pendingReports = %d entries, want none", n)
	}
}

// TestPlanReconciler_PendingReportsAreBounded: while Events cannot be created
// at all, the pending reports stop growing and keep the newest.
func TestPlanReconciler_PendingReportsAreBounded(t *testing.T) {
	p := planHourly()
	pending := make([]backupsv1alpha1.PlanSkipReport, 0, maxPendingReports)
	for i := range maxPendingReports {
		pending = append(pending, backupsv1alpha1.PlanSkipReport{Time: metav1.NewTime(at("12:00:00").Add(-time.Duration(maxPendingReports-i) * 24 * time.Hour))})
	}
	p.Status.Schedule = &backupsv1alpha1.PlanScheduleStatus{
		Cron:             p.Spec.Schedule.Cron,
		LastScheduleTime: metav1.NewTime(at("11:55:30")),
		PendingReports:   pending,
	}
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	eventErr := errors.New("events unavailable")
	f.failEventCreates(eventErr)
	f.passAt("12:05:01")
	got := f.schedule().PendingReports
	if len(got) != maxPendingReports || !got[len(got)-1].Time.Time.Equal(at("12:00:00")) || !got[0].Time.Time.Equal(pending[1].Time.Time) {
		t.Errorf("pendingReports = %+v, want the %d newest, ending with the 12:00 skip", got, maxPendingReports)
	}
}

// TestPlanReconciler_StalePlanReadDecidesNothing: a pass that read an older
// Plan than the apiserver holds, as a cache that lags or a second instance
// during a leader handover would, fails its status write and starts nothing.
func TestPlanReconciler_StalePlanReadDecidesNothing(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	stale := f.plan()
	f.passAt("11:50:00")
	f.intercept(func(funcs *interceptor.Funcs) {
		funcs.Get = func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if got, ok := obj.(*backupsv1alpha1.Plan); ok {
				stale.DeepCopyInto(got)
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		}
	})
	f.now = planTestNow
	if _, err := f.reconcile(); !apierrors.IsConflict(err) {
		t.Fatalf("Reconcile error = %v, want a conflict", err)
	}
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d from a stale read, want none", f.runCreates)
	}
}

// TestPlanReconciler_InvalidCronIsNotReady: a schedule that does not parse
// shows on the Plan's Ready condition, which is what the console reads, and
// leaves the schedule record alone.
func TestPlanReconciler_InvalidCronIsNotReady(t *testing.T) {
	p := planEveryMinute()
	p.Spec.Schedule.Cron = "not a valid cron"
	_, got, _ := reconcilePlan(t, p)
	if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionFalse {
		t.Errorf("%s condition = %+v, want False", backupsv1alpha1.PlanConditionReady, ready)
	}
	if got.Status.Schedule != nil {
		t.Errorf("status.schedule = %+v, want it untouched", got.Status.Schedule)
	}
	assertReasonsValid(t, got)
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

// TestPlanReconciler_ValidCronClearsTheError: a schedule fixed after it did
// not parse clears the Error condition.
func TestPlanReconciler_ValidCronClearsTheError(t *testing.T) {
	p := planHourly()
	p.Status.Conditions = []metav1.Condition{{
		Type:               backupsv1alpha1.PlanConditionError,
		Status:             metav1.ConditionTrue,
		Reason:             "InvalidCron",
		LastTransitionTime: metav1.NewTime(planTestNow.Add(-time.Hour)),
	}}
	_, got, _ := reconcilePlan(t, p)
	if c := condition(got, backupsv1alpha1.PlanConditionError); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("%s condition = %+v, want False", backupsv1alpha1.PlanConditionError, c)
	}
	assertReasonsValid(t, got)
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

// TestPlanReconciler_CreateErrorIsRetried: a failed create of the started run
// is retried within the requeue delay rather than under a backoff, shows on
// Ready from the next pass, and a later pass inside the window creates it.
func TestPlanReconciler_CreateErrorIsRetried(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("admission webhook unavailable"))
	if res := f.pass(); res.RequeueAfter <= 0 || res.RequeueAfter > minRequeueDelay {
		t.Errorf("RequeueAfter = %s, want at most %s to retry the create", res.RequeueAfter, minRequeueDelay)
	}
	f.passAt("12:01:00")
	got := f.plan()
	if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "RunNotCreated" || !strings.Contains(ready.Message, dueJobName(t, p)) {
		t.Errorf("%s condition = %+v, want False/RunNotCreated naming the run", backupsv1alpha1.PlanConditionReady, ready)
	}
	assertReasonsValid(t, got)
	f.restore()
	f.passAt("12:02:00")
	if jobs := f.jobs(); !slices.Equal(jobs, []string{dueJobName(t, p)}) {
		t.Errorf("BackupJobs = %v, want the started run created on retry", jobs)
	}
	assertNotHeld(t, f.plan())
	if s := f.schedule(); s.PendingRunTime != nil || s.LastStartedTime == nil || !s.LastStartedTime.Time.Equal(at("12:00:00")) {
		t.Errorf("status.schedule = %+v, want the 12:00 run started and nothing pending", s)
	}
}

// TestPlanReconciler_RunsThatCannotBeCreatedAreReported: with every create
// failing, a minutely Plan reports its skipped runs as one series and says
// why on Ready.
func TestPlanReconciler_RunsThatCannotBeCreatedAreReported(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("quota exceeded"))
	var written []metav1.ConditionStatus
	f.intercept(func(funcs *interceptor.Funcs) {
		update := funcs.SubResourceUpdate
		funcs.SubResourceUpdate = func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if got, ok := obj.(*backupsv1alpha1.Plan); ok {
				if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready != nil {
					written = append(written, ready.Status)
				}
			}
			return update(ctx, cl, sub, obj, opts...)
		}
	})
	for now := at("12:00:30"); !now.After(at("12:15:00")); now = now.Add(30 * time.Second) {
		f.now = now
		f.pass()
		got := f.plan()
		if held := condition(got, backupsv1alpha1.PlanConditionRunHeld); held != nil {
			t.Fatalf("at %s %s = %+v, want none: no BackupJob exists to hold the Plan", now.Format(time.TimeOnly), backupsv1alpha1.PlanConditionRunHeld, held)
		}
		if now.After(at("12:01:00")) {
			if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Reason != backupsv1alpha1.PlanReasonRunNotCreated {
				t.Fatalf("at %s %s = %+v, want False/%s", now.Format(time.TimeOnly), backupsv1alpha1.PlanConditionReady, ready, backupsv1alpha1.PlanReasonRunNotCreated)
			}
		}
	}
	if slices.Contains(written, metav1.ConditionTrue) {
		t.Errorf("Ready written as %v, want it never True while no run can be created", written)
	}
	assertSkipEvents(t, f, p, at("12:00:00"))
	s := f.schedule()
	if s.LastSkip == nil || s.LastSkip.Count < 2 || s.LastSkip.BackupJob != nil {
		t.Errorf("lastSkip = %+v, want a series of skips behind no BackupJob", s.LastSkip)
	}
}

// TestPlanReconciler_SkipReportRetriedWithoutANextTick: a failing report is
// retried even for a schedule with no next tick.
func TestPlanReconciler_SkipReportRetriedWithoutANextTick(t *testing.T) {
	p := planHourly()
	p.Spec.Schedule.Cron = "0 0 30 2 *"
	p.Status.Schedule = &backupsv1alpha1.PlanScheduleStatus{
		Cron:             p.Spec.Schedule.Cron,
		LastScheduleTime: metav1.NewTime(at("11:55:30")),
		PendingReports:   []backupsv1alpha1.PlanSkipReport{{Time: metav1.NewTime(at("11:00:00"))}},
	}
	f := newPlanFixture(t, p)
	f.failEventCreates(errors.New("events unavailable"))
	if res := f.pass(); res.RequeueAfter != minRequeueDelay {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, minRequeueDelay)
	}
}

// TestPlanReconciler_UnreadableRunsHoldTheRun: without the list of its runs
// the Plan cannot tell whether one is still going, so it creates nothing and
// retries rather than starting a run on top of an unfinished one.
func TestPlanReconciler_UnreadableRunsHoldTheRun(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	listErr := errors.New("apiserver unavailable")
	f.intercept(func(funcs *interceptor.Funcs) {
		funcs.List = func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*backupsv1alpha1.BackupJobList); ok {
				return listErr
			}
			return cl.List(ctx, list, opts...)
		}
	})
	if _, err := f.reconcile(); !errors.Is(err, listErr) {
		t.Fatalf("Reconcile error = %v, want the list error", err)
	}
	if jobs := f.jobs(); len(jobs) != 0 {
		t.Errorf("BackupJobs = %v, want none created while the runs could not be read", jobs)
	}
}

// TestPlanReconciler_StatusWriteErrorIsReturnedBeforeAnyRun: the run is
// created only after the status records its start, so a failed write starts
// nothing.
func TestPlanReconciler_StatusWriteErrorIsReturnedBeforeAnyRun(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	writeErr := errors.New("apiserver unavailable")
	f.intercept(func(funcs *interceptor.Funcs) {
		funcs.SubResourceUpdate = func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			return writeErr
		}
	})
	if _, err := f.reconcile(); !errors.Is(err, writeErr) {
		t.Fatalf("Reconcile error = %v, want the status write error", err)
	}
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d before the start was recorded, want none", f.runCreates)
	}
}

// TestPlanReconciler_RequeuesUntilTheNextTickOnItsClock: before the next tick
// the Plan waits exactly until it, measured on the same clock it decided by.
func TestPlanReconciler_RequeuesUntilTheNextTickOnItsClock(t *testing.T) {
	p := planEveryMinute()
	p.Spec.Schedule.Cron = "0 13 * * *"
	res, _, jobs := reconcilePlan(t, p)
	if len(jobs) != 0 {
		t.Fatalf("BackupJobs = %v before the tick, want none", jobs)
	}
	if want := 59*time.Minute + 30*time.Second; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, want)
	}
}

// TestPlanReconciler_HoldOfAStartedRunWithoutPhase: a run without a phase is
// described as such, pointing at its Ready condition.
func TestPlanReconciler_HoldOfAStartedRunWithoutPhase(t *testing.T) {
	p := planHourly()
	_, got, _ := reconcilePlan(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseEmpty, true))
	held := assertHeld(t, got, backupsv1alpha1.PlanReasonPreviousRunActive, "nightly-previous")
	if !strings.Contains(held.Message, "no phase yet") {
		t.Errorf("%s message %q does not say the run has no phase", backupsv1alpha1.PlanConditionRunHeld, held.Message)
	}
}

// TestPlanReconciler_HoldRechecksAtTheDeadline: a hold close to its deadline
// is rechecked just after it rather than a full requeue delay later.
func TestPlanReconciler_HoldRechecksAtTheDeadline(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	res := f.passAt("12:04:45")
	if want := 16 * time.Second; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, want)
	}
}

// TestPlanReconciler_TicksInTheZoneOfTheClock: the recorded schedule reads
// back in the local zone, and the ticks after it are still taken in the zone
// of the clock the Plan decides by.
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

// TestPlanReconciler_StartEndsASeries: a run that starts between two skips
// behind the same BackupJob ends the series, so the later skip is reported.
func TestPlanReconciler_StartEndsASeries(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.passAt("12:05:01")
	f.addRun(planRun(p, runName(p, at("13:00:00")), backupsv1alpha1.BackupJobPhaseSucceeded, false))
	f.passAt("13:00:30")
	f.passAt("14:00:30")
	f.passAt("14:05:01")
	assertSkipEvents(t, f, p, at("12:00:00"), at("14:00:00"))
}

// TestPlanReconciler_EditedScheduleDoesNotReachBack: a schedule edited after
// a long quiet spell does not report the ticks it would have had before.
func TestPlanReconciler_EditedScheduleDoesNotReachBack(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.passAt("11:50:00")
	changed := f.plan()
	changed.Spec.Schedule.Cron = "47 * * * *"
	if err := f.c.Update(context.Background(), changed); err != nil {
		t.Fatalf("update the schedule: %v", err)
	}
	f.passAt("12:10:00")
	assertSkipEvents(t, f, p)
}

// TestPlanReconciler_ExistingRunSupersedesHeldTicks: held ticks before a tick
// whose run exists are superseded by it, and nothing is held any more.
func TestPlanReconciler_ExistingRunSupersedesHeldTicks(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.addRun(planRun(p, runName(p, at("12:00:00")), backupsv1alpha1.BackupJobPhaseRunning, false))
	f.passAt("12:00:40")
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_DeletedRunIsNotRecreated: a started run deleted after
// its starting window, by retention or by hand, is not created again.
func TestPlanReconciler_DeletedRunIsNotRecreated(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.pass()
	f.deleteRun(dueJobName(t, p))
	f.passAt("12:02:00")
	f.passAt("12:10:00")
	if jobs := f.jobs(); len(jobs) != 0 {
		t.Errorf("BackupJobs = %v, want the deleted run left deleted", jobs)
	}
}

// TestPlanReconciler_FailingSkipReportKeepsTheSchedule: while skip Events
// cannot be created the Plan still starts its next run on time, rather than
// retrying the report under a backoff that outgrows the starting deadline.
func TestPlanReconciler_FailingSkipReportKeepsTheSchedule(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.failEventCreates(errors.New("events unavailable"))
	f.passAt("12:05:01")
	f.setPhase("nightly-previous", backupsv1alpha1.BackupJobPhaseSucceeded)
	f.passAt("13:00:30")
	if jobs := f.jobs(); !slices.Contains(jobs, runName(p, at("13:00:00"))) {
		t.Errorf("BackupJobs = %v, want the 13:00 run started while reports fail", jobs)
	}
}

// TestPlanReconciler_RunNotCreatedByItsDeadlineIsReported: a started run
// that could not be created by its starting deadline is reported as skipped
// rather than dropped.
func TestPlanReconciler_RunNotCreatedByItsDeadlineIsReported(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	createErr := errors.New("admission webhook unavailable")
	f.intercept(func(funcs *interceptor.Funcs) {
		create := funcs.Create
		funcs.Create = func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*backupsv1alpha1.BackupJob); ok {
				return createErr
			}
			return create(ctx, cl, obj, opts...)
		}
	})
	f.pass()
	f.passAt("12:05:01")
	assertSkipEvents(t, f, p, at("12:00:00"))
	s := f.schedule()
	if s.PendingRunTime != nil || s.LastSkip == nil || s.LastSkip.BackupJob != nil {
		t.Errorf("status.schedule = %+v, want the run no longer pending and a skip behind no BackupJob", s)
	}
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_CreatedRunIsNoLongerPending: once its run exists the
// started tick is no longer pending.
func TestPlanReconciler_CreatedRunIsNoLongerPending(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.pass()
	if s := f.schedule(); s.PendingRunTime != nil || s.LastStartedTime == nil {
		t.Errorf("status.schedule = %+v, want the run started and nothing pending", s)
	}
}

// TestPlanReconciler_HoldRechecksAtTheOldestDeadline: with several ticks held
// the recheck comes at the deadline of the oldest, the first to be skipped.
func TestPlanReconciler_HoldRechecksAtTheOldestDeadline(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	res := f.passAt("12:00:59")
	if want := 2 * time.Second; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, want)
	}
}

// TestPlanReconciler_RunSeenIsNoLongerPending: a pending run the Plan finds
// existing, after the write that cleared it was lost, is not created again.
func TestPlanReconciler_RunSeenIsNoLongerPending(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "in window", true: "past the deadline"}[late], func(t *testing.T) { runSeenIsNoLongerPending(t, late) })
	}
}

func runSeenIsNoLongerPending(t *testing.T, late bool) {
	p := planHourly()
	f := newPlanFixture(t, p)
	attempts := 0
	writeErr := errors.New("apiserver unavailable")
	f.intercept(func(funcs *interceptor.Funcs) {
		create, update := funcs.Create, funcs.SubResourceUpdate
		funcs.Create = func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*backupsv1alpha1.BackupJob); ok {
				attempts++
			}
			return create(ctx, cl, obj, opts...)
		}
		funcs.SubResourceUpdate = func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if got, ok := obj.(*backupsv1alpha1.Plan); ok && got.Status.Schedule != nil && got.Status.Schedule.LastStartedTime != nil && got.Status.Schedule.PendingRunTime == nil {
				return writeErr
			}
			return update(ctx, cl, sub, obj, opts...)
		}
	})
	if _, err := f.reconcile(); !errors.Is(err, writeErr) {
		t.Fatalf("Reconcile error = %v, want the injected write error", err)
	}
	f.intercept(func(funcs *interceptor.Funcs) { funcs.SubResourceUpdate = f.base.SubResourceUpdate })
	if late {
		// Past the deadline, a run the cache has not seen is confirmed
		// against the apiserver before it counts as never created.
		f.cacheMisses[dueJobName(t, p)] = true
		f.passAt("12:05:01")
		assertSkipEvents(t, f, p)
	} else {
		f.passAt("12:01:00")
	}
	if attempts != 1 {
		t.Errorf("BackupJob creates attempted = %d, want 1", attempts)
	}
	if s := f.schedule(); s.PendingRunTime != nil || s.LastStartedTime == nil || !s.LastStartedTime.Time.Equal(at("12:00:00")) {
		t.Errorf("status.schedule = %+v, want the 12:00 run started and nothing pending", s)
	}
}

// TestPlanReconciler_StartingARunKeepsReady: a run created in the pass that
// starts it is never reported as not created, so a Ready Plan stays Ready
// without a transition.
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

// TestPlanReconciler_LostAckIsNotACreateFailure: a run created by a pass
// whose acknowledging write was lost is not reported as not created when the
// next pass, with a cache that has not seen it, finds it existing.
func TestPlanReconciler_LostAckIsNotACreateFailure(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	var reasons []string
	lose := true
	writeErr := errors.New("apiserver unavailable")
	f.intercept(func(funcs *interceptor.Funcs) {
		update := funcs.SubResourceUpdate
		funcs.SubResourceUpdate = func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			got := obj.(*backupsv1alpha1.Plan)
			if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready != nil {
				reasons = append(reasons, ready.Reason)
			}
			if lose && got.Status.Schedule != nil && got.Status.Schedule.LastStartedTime != nil {
				lose = false
				return writeErr
			}
			return update(ctx, cl, sub, obj, opts...)
		}
	})
	if _, err := f.reconcile(); !errors.Is(err, writeErr) {
		t.Fatalf("Reconcile error = %v, want the injected write error", err)
	}
	f.cacheMisses[dueJobName(t, p)] = true
	f.passAt("12:01:00")
	if slices.Contains(reasons, backupsv1alpha1.PlanReasonRunNotCreated) {
		t.Errorf("Ready reasons written %v, want no %s for a run that exists", reasons, backupsv1alpha1.PlanReasonRunNotCreated)
	}
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_StaleReadOfAPendingRunCreatesNothing: a pass that would
// create a pending run checks first that the Plan it read is current, even
// when its decision changes nothing, so a stale read cannot recreate a run
// deleted since.
func TestPlanReconciler_StaleReadOfAPendingRunCreatesNothing(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("admission webhook unavailable"))
	f.pass()
	f.passAt("12:00:45")
	stale := f.plan()
	f.restore()
	f.passAt("12:01:00")
	f.deleteRun(dueJobName(t, p))
	f.intercept(func(funcs *interceptor.Funcs) {
		funcs.Get = func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if got, ok := obj.(*backupsv1alpha1.Plan); ok {
				stale.DeepCopyInto(got)
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		}
	})
	f.now = at("12:02:00")
	if _, err := f.reconcile(); !apierrors.IsConflict(err) {
		t.Fatalf("Reconcile error = %v, want a conflict", err)
	}
	if f.runCreates != 1 {
		t.Errorf("BackupJobs created = %d, want 1: the stale read recreated the deleted run", f.runCreates)
	}
}

// TestPlanReconciler_FailedCreateClearsTheHold: when the run a tick was held
// behind finishes and the tick's own run cannot be created, the Plan reports
// the failed create rather than the finished run.
func TestPlanReconciler_FailedCreateClearsTheHold(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.setPhase("nightly-previous", backupsv1alpha1.BackupJobPhaseSucceeded)
	f.failRunCreates(errors.New("quota exceeded"))
	f.passAt("12:01:00")
	got := f.plan()
	if held := condition(got, backupsv1alpha1.PlanConditionRunHeld); held != nil {
		t.Errorf("%s condition = %+v, want none once nightly-previous finished", backupsv1alpha1.PlanConditionRunHeld, held)
	}
	if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Reason != backupsv1alpha1.PlanReasonRunNotCreated {
		t.Errorf("%s condition = %+v, want %s", backupsv1alpha1.PlanConditionReady, ready, backupsv1alpha1.PlanReasonRunNotCreated)
	}
}

// TestPlanReconciler_DeletedRunDoesNotHoldNextTick: a started run deleted
// before the cache saw it holds only its own starting window, so the Plan
// starts its next run.
func TestPlanReconciler_DeletedRunDoesNotHoldNextTick(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.pass()
	f.deleteRun(dueJobName(t, p))
	f.passAt("12:10:00")
	f.passAt("13:00:30")
	if jobs := f.jobs(); !slices.Equal(jobs, []string{runName(p, at("13:00:00"))}) {
		t.Errorf("BackupJobs = %v, want the 13:00 run", jobs)
	}
}

// TestPlanReconciler_InvalidCronClearsTheHold: a schedule that stops parsing
// during a hold no longer reports the hold.
func TestPlanReconciler_InvalidCronClearsTheHold(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	changed := f.plan()
	changed.Spec.Schedule.Cron = "not a valid cron"
	if err := f.c.Update(context.Background(), changed); err != nil {
		t.Fatalf("update the schedule: %v", err)
	}
	f.passAt("12:01:00")
	if held := condition(f.plan(), backupsv1alpha1.PlanConditionRunHeld); held != nil {
		t.Errorf("%s condition = %+v, want none with no schedule to hold", backupsv1alpha1.PlanConditionRunHeld, held)
	}
}

// TestPlanReconciler_AllowStartsBesideAnUnfinishedRun: a Plan that allows
// overlapping runs, as one without a policy does, starts a due run while an
// earlier one is unfinished.
func TestPlanReconciler_AllowStartsBesideAnUnfinishedRun(t *testing.T) {
	for _, policy := range []backupsv1alpha1.PlanConcurrencyPolicy{"", backupsv1alpha1.PlanConcurrencyAllow} {
		t.Run(string(policy), func(t *testing.T) {
			p := planHourly()
			p.Spec.ConcurrencyPolicy = policy
			_, got, jobs := reconcilePlan(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
			if !slices.Contains(jobs, dueJobName(t, p)) {
				t.Fatalf("BackupJobs = %v, want the due run started beside nightly-previous", jobs)
			}
			assertNotHeld(t, got)
		})
	}
}

// TestPlanReconciler_AllowKeepsARunThatCannotBeCreated: under Allow a run
// that cannot be created still waits for its deadline and is reported as
// skipped, rather than being replaced by the next tick's run.
func TestPlanReconciler_AllowKeepsARunThatCannotBeCreated(t *testing.T) {
	p := planEveryMinute()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("quota exceeded"))
	for now := at("12:00:30"); !now.After(at("12:05:30")); now = now.Add(30 * time.Second) {
		f.now = now
		f.pass()
	}
	assertSkipEvents(t, f, p, at("12:00:00"))
}

// TestPlanReconciler_SwitchingToAllowReleasesAHold: a hold ends as soon as
// the Plan allows overlapping runs.
func TestPlanReconciler_SwitchingToAllowReleasesAHold(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	changed := f.plan()
	changed.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	if err := f.c.Update(context.Background(), changed); err != nil {
		t.Fatalf("update the policy: %v", err)
	}
	f.passAt("12:01:00")
	if jobs := f.jobs(); !slices.Contains(jobs, dueJobName(t, p)) {
		t.Fatalf("BackupJobs = %v, want the held run started", jobs)
	}
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_SwitchingToAllowEndsTheSkipReport: a skip report that
// says the next run is held as well ends once the Plan allows overlapping
// runs.
func TestPlanReconciler_SwitchingToAllowEndsTheSkipReport(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.passAt("12:05:01")
	changed := f.plan()
	changed.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	if err := f.c.Update(context.Background(), changed); err != nil {
		t.Fatalf("update the policy: %v", err)
	}
	f.passAt("12:10:00")
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_AllowDoesNotWaitForTheCache: under Allow a run the cache
// has not seen yet does not hold the next tick.
func TestPlanReconciler_AllowDoesNotWaitForTheCache(t *testing.T) {
	p := planEveryMinute()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	f.pass()
	f.cacheMisses[runName(p, at("12:00:00"))] = true
	f.passAt("12:01:30")
	if jobs := f.jobs(); !slices.Contains(jobs, runName(p, at("12:01:00"))) {
		t.Errorf("BackupJobs = %v, want the 12:01 run started", jobs)
	}
}

// TestPlanReconciler_AllowStartsTheNextTickOnceThePendingRunExists: under
// Allow a tick that waited only for a pending run is not reported as held
// once the pass creates that run, and starts right after.
func TestPlanReconciler_AllowStartsTheNextTickOnceThePendingRunExists(t *testing.T) {
	p := planEveryMinute()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("admission webhook unavailable"))
	f.pass()
	f.restore()
	res := f.passAt("12:01:30")
	assertNotHeld(t, f.plan())
	if res.RequeueAfter != time.Second {
		t.Errorf("RequeueAfter = %s, want the next tick decided right away", res.RequeueAfter)
	}
	f.passAt("12:01:31")
	if jobs := f.jobs(); !slices.Contains(jobs, runName(p, at("12:01:00"))) {
		t.Errorf("BackupJobs = %v, want the 12:01 run started", jobs)
	}
}

// TestPlanReconciler_ForbidHoldsBehindAPendingRunOnceCreated: under Forbid a
// pending run a pass creates goes on holding the ticks after it.
func TestPlanReconciler_ForbidHoldsBehindAPendingRunOnceCreated(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("admission webhook unavailable"))
	f.pass()
	f.restore()
	f.passAt("12:01:30")
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonPreviousRunActive, runName(p, at("12:00:00")))
}

// TestPlanReconciler_AllowRetriesAFailingCreateAtTheRequeueDelay: a create
// that keeps failing is retried at the requeue delay, not in a tight loop.
func TestPlanReconciler_AllowRetriesAFailingCreateAtTheRequeueDelay(t *testing.T) {
	p := planEveryMinute()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("quota exceeded"))
	f.pass()
	if res := f.passAt("12:01:30"); res.RequeueAfter != minRequeueDelay {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, minRequeueDelay)
	}
}

// TestPlanReconciler_EditedScheduleKeepsItsRecord: a schedule edit does not
// move the record back, so a tick of the new schedule before the edit and
// before the latest decided tick does not start a run.
func TestPlanReconciler_EditedScheduleKeepsItsRecord(t *testing.T) {
	p := planEveryMinute()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	f.pass()
	changed := f.plan()
	changed.Spec.Schedule.Cron = "59 * * * *"
	if err := f.c.Update(context.Background(), changed); err != nil {
		t.Fatalf("update the schedule: %v", err)
	}
	f.passAt("12:00:40")
	if jobs := f.jobs(); !slices.Equal(jobs, []string{runName(p, at("12:00:00"))}) {
		t.Errorf("BackupJobs = %v, want only the 12:00 run", jobs)
	}
}

// TestPlanReconciler_AllowCreateWithoutHeldTicksWaitsForTheNextTick: a
// pending run created with no tick waiting behind it needs no early pass.
func TestPlanReconciler_AllowCreateWithoutHeldTicksWaitsForTheNextTick(t *testing.T) {
	p := planHourly()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("admission webhook unavailable"))
	f.pass()
	f.restore()
	if res := f.passAt("12:01:30"); res.RequeueAfter != 58*time.Minute+30*time.Second {
		t.Errorf("RequeueAfter = %s, want %s until the next tick", res.RequeueAfter, 58*time.Minute+30*time.Second)
	}
}

// TestPlanReconciler_InvalidCronWriteErrorIsReturned: a failed write of an
// unparsable schedule's status is returned for a retry.
func TestPlanReconciler_InvalidCronWriteErrorIsReturned(t *testing.T) {
	p := planHourly()
	p.Spec.Schedule.Cron = "not a valid cron"
	f := newPlanFixture(t, p)
	writeErr := errors.New("apiserver unavailable")
	f.intercept(func(funcs *interceptor.Funcs) {
		funcs.SubResourceUpdate = func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			return writeErr
		}
	})
	if _, err := f.reconcile(); !errors.Is(err, writeErr) {
		t.Fatalf("Reconcile error = %v, want the status write error", err)
	}
}

// TestPlanReconciler_FailingReportKeepsAnEarlierRecheck: a failing report
// does not postpone a recheck due sooner, such as a held tick's deadline.
func TestPlanReconciler_FailingReportKeepsAnEarlierRecheck(t *testing.T) {
	p := planHourly()
	p.Status.Schedule = &backupsv1alpha1.PlanScheduleStatus{
		Cron:             p.Spec.Schedule.Cron,
		LastScheduleTime: metav1.NewTime(at("11:59:45")),
		PendingReports:   []backupsv1alpha1.PlanSkipReport{{Time: metav1.NewTime(at("11:00:00"))}},
	}
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.failEventCreates(errors.New("events unavailable"))
	if res := f.passAt("12:04:45"); res.RequeueAfter != 16*time.Second {
		t.Errorf("RequeueAfter = %s, want %s, the held tick's deadline", res.RequeueAfter, 16*time.Second)
	}
}

// TestPlanReconciler_MissedRunIsNotHeldBehindALaterRun: a run missed with
// nothing unfinished is not reported as held behind a run started later.
func TestPlanReconciler_MissedRunIsNotHeldBehindALaterRun(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.passAt("11:58:00")
	f.passAt("12:20:00")
	f.addRun(planRun(p, "nightly-manual", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.passAt("12:30:00")
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_SkipBehindTheRunItStartedIsReported: a skip behind the
// Plan's own earlier run is reported, though a run started before it.
func TestPlanReconciler_SkipBehindTheRunItStartedIsReported(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.pass()
	f.passAt("13:00:30")
	f.passAt("13:05:01")
	assertHeld(t, f.plan(), backupsv1alpha1.PlanReasonRunSkipped, runName(p, at("12:00:00")))
}

// TestPlanReconciler_SkipReportWithoutANextTickRechecksAtTheCeiling: a skip
// report under a schedule with no next tick is rechecked when its BackupJob
// reaches the hold ceiling.
func TestPlanReconciler_SkipReportWithoutANextTickRechecksAtTheCeiling(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.pass()
	f.passAt("12:05:01")
	changed := f.plan()
	changed.Spec.Schedule.Cron = "0 0 30 2 *"
	if err := f.c.Update(context.Background(), changed); err != nil {
		t.Fatalf("update the schedule: %v", err)
	}
	res := f.passAt("12:10:00")
	if want := planTestNow.Add(-time.Hour + planRunHoldCeiling).Sub(f.now); res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s until the BackupJob reaches the ceiling", res.RequeueAfter, want)
	}
}

// TestPlanReconciler_RunSeenFinishedDoesNotHold: a started run the cache
// already shows finished holds nothing, inside its starting window too.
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

// TestPlanReconciler_GetErrorIsReturned: a Plan that cannot be read is
// retried, unlike one that is gone.
func TestPlanReconciler_GetErrorIsReturned(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	getErr := errors.New("apiserver unavailable")
	f.intercept(func(funcs *interceptor.Funcs) {
		funcs.Get = func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return getErr
		}
	})
	if _, err := f.reconcile(); !errors.Is(err, getErr) {
		t.Fatalf("Reconcile error = %v, want the get error", err)
	}
}

// TestPlanReconciler_ValidCronAddsNoErrorCondition: a Plan whose schedule
// always parsed carries no Error condition.
func TestPlanReconciler_ValidCronAddsNoErrorCondition(t *testing.T) {
	_, got, _ := reconcilePlan(t, planHourly())
	if c := condition(got, backupsv1alpha1.PlanConditionError); c != nil {
		t.Errorf("%s condition = %+v, want none", backupsv1alpha1.PlanConditionError, c)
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
	if s := f.schedule(); s.LastSkip != nil || !s.LastScheduleTime.Time.Equal(at("11:55:30")) {
		t.Errorf("status.schedule = %+v, want nothing decided", s)
	}
}

// TestPlanReconciler_FailingCreateWritesOnlyItsCheck: a pass whose create
// fails as before writes the status only for its freshness check.
func TestPlanReconciler_FailingCreateWritesOnlyItsCheck(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("admission webhook unavailable"))
	f.pass()
	f.passAt("12:00:45")
	before := f.statusWrites
	f.passAt("12:01:00")
	if n := f.statusWrites - before; n != 1 {
		t.Errorf("status written %d times in a pass that changes nothing, want 1", n)
	}
}

// TestPlanReconciler_PendingReportsFillUpToTheBound: below the bound no
// pending report is dropped.
func TestPlanReconciler_PendingReportsFillUpToTheBound(t *testing.T) {
	p := planHourly()
	pending := make([]backupsv1alpha1.PlanSkipReport, 0, maxPendingReports-1)
	for i := range maxPendingReports - 1 {
		pending = append(pending, backupsv1alpha1.PlanSkipReport{Time: metav1.NewTime(at("12:00:00").Add(-time.Duration(maxPendingReports-i) * 24 * time.Hour))})
	}
	p.Status.Schedule = &backupsv1alpha1.PlanScheduleStatus{
		Cron:             p.Spec.Schedule.Cron,
		LastScheduleTime: metav1.NewTime(at("11:55:30")),
		PendingReports:   pending,
	}
	f := newPlanFixture(t, p, planRun(p, "nightly-previous", backupsv1alpha1.BackupJobPhaseRunning, true))
	f.failEventCreates(errors.New("events unavailable"))
	f.passAt("12:05:01")
	if got := f.schedule().PendingReports; len(got) != maxPendingReports || !got[0].Time.Time.Equal(pending[0].Time.Time) {
		t.Errorf("pendingReports = %+v, want all %d kept", got, maxPendingReports)
	}
}

// TestPlanReconciler_ForbidChecksTheAPIServerBeforeStarting: under Forbid a
// run starts only once the apiserver confirms nothing holds it, so a run the
// cache has not seen yet, its own starting window over, still holds the next
// tick.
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

// TestPlanReconciler_DeletedStartedRunDoesNotHold: a started run deleted
// inside its starting window holds nothing once the apiserver confirms it is
// gone.
func TestPlanReconciler_DeletedStartedRunDoesNotHold(t *testing.T) {
	p := planEveryMinute()
	f := newPlanFixture(t, p)
	f.pass()
	f.deleteRun(runName(p, at("12:00:00")))
	f.passAt("12:01:30")
	if jobs := f.jobs(); !slices.Contains(jobs, runName(p, at("12:01:00"))) {
		t.Errorf("BackupJobs = %v, want the 12:01 run started", jobs)
	}
	assertNotHeld(t, f.plan())
}

// TestPlanReconciler_LaterRunSupersedesAPendingOne: a pending run whose create
// keeps failing is superseded by a later tick whose run exists, and the
// record keeps the later tick.
func TestPlanReconciler_LaterRunSupersedesAPendingOne(t *testing.T) {
	p := planEveryMinute()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	f.failRunCreates(errors.New("admission webhook unavailable"))
	f.pass()
	f.addRun(planRun(p, runName(p, at("12:01:00")), backupsv1alpha1.BackupJobPhaseRunning, false))
	f.restore()
	f.passAt("12:01:30")
	s := f.schedule()
	if s.PendingRunTime != nil || s.LastStartedTime == nil || !s.LastStartedTime.Time.Equal(at("12:01:00")) {
		t.Errorf("status.schedule = %+v, want the 12:01 run started and nothing pending", s)
	}
	if slices.Contains(f.jobs(), runName(p, at("12:00:00"))) {
		t.Errorf("the superseded 12:00 run was created")
	}
}

// TestPlanReconciler_ScheduleWithoutTicksIsNotReady: a schedule that parses
// but never ticks starts no run, and Ready says so.
func TestPlanReconciler_ScheduleWithoutTicksIsNotReady(t *testing.T) {
	p := planHourly()
	p.Spec.Schedule.Cron = "0 0 30 2 *"
	_, got, _ := reconcilePlan(t, p)
	if ready := condition(got, backupsv1alpha1.PlanConditionReady); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != backupsv1alpha1.PlanReasonNoScheduledRun {
		t.Errorf("%s condition = %+v, want False/%s", backupsv1alpha1.PlanConditionReady, ready, backupsv1alpha1.PlanReasonNoScheduledRun)
	}
	assertReasonsValid(t, got)
}

// TestPlanReconciler_MissedRunIsNotBlamedOnALaterRun: a tick missed before a
// BackupJob of the Plan existed is reported without naming that BackupJob.
func TestPlanReconciler_MissedRunIsNotBlamedOnALaterRun(t *testing.T) {
	p := planHourly()
	f := newPlanFixture(t, p)
	f.passAt("11:58:00")
	late := planRun(p, "nightly-late", backupsv1alpha1.BackupJobPhaseRunning, true)
	late.CreationTimestamp = metav1.NewTime(at("12:10:00"))
	f.addRun(late)
	f.passAt("12:20:00")
	evs := assertSkipEvents(t, f, p, at("12:00:00"))
	if strings.Contains(evs[0].Note, "nightly-late") {
		t.Errorf("Event note %q blames a BackupJob created after the deadline", evs[0].Note)
	}
	if skip := f.schedule().LastSkip; skip == nil || skip.BackupJob != nil {
		t.Errorf("lastSkip = %+v, want a skip behind no BackupJob", skip)
	}
}

// TestPlanReconciler_CappedPassStartsNothing: a pass that stops at the tick
// cap inside the starting window leaves the start to the pass that sees the
// newest tick.
func TestPlanReconciler_CappedPassStartsNothing(t *testing.T) {
	p := planEveryMinute()
	p.Spec.Schedule.Cron = "@every 1s"
	p.Status.Schedule = &backupsv1alpha1.PlanScheduleStatus{
		Cron:             p.Spec.Schedule.Cron,
		LastScheduleTime: metav1.NewTime(planTestNow.Add(-(maxTicksPerPass + 100) * time.Second)),
	}
	f := newPlanFixture(t, p)
	if res := f.pass(); res.RequeueAfter != time.Second {
		t.Fatalf("RequeueAfter = %s, want the backlog continued", res.RequeueAfter)
	}
	if jobs := f.jobs(); len(jobs) != 0 {
		t.Fatalf("BackupJobs = %v after a capped pass, want none", jobs)
	}
	if ready := condition(f.plan(), backupsv1alpha1.PlanConditionReady); ready != nil && ready.Reason == backupsv1alpha1.PlanReasonNoScheduledRun {
		t.Errorf("%s condition = %+v in the middle of a backlog", backupsv1alpha1.PlanConditionReady, ready)
	}
	f.pass()
	if jobs := f.jobs(); !slices.Equal(jobs, []string{runName(p, planTestNow)}) {
		t.Errorf("BackupJobs = %v, want only the newest tick's run", jobs)
	}
}

// TestPlanReconciler_AllowStartsFromTheCache: under Allow nothing can hold a
// run the cache does not show, so starting one reads no uncached list.
func TestPlanReconciler_AllowStartsFromTheCache(t *testing.T) {
	p := planEveryMinute()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	f.pass()
	f.passAt("12:01:30")
	if f.apiLists != 0 {
		t.Errorf("uncached BackupJob lists = %d, want none", f.apiLists)
	}
}

// TestPlanReconciler_CacheListErrorIsReturned: a Plan under Allow does not
// start a run from a cache it could not read.
func TestPlanReconciler_CacheListErrorIsReturned(t *testing.T) {
	p := planHourly()
	p.Spec.ConcurrencyPolicy = backupsv1alpha1.PlanConcurrencyAllow
	f := newPlanFixture(t, p)
	listErr := errors.New("cache not synced")
	f.cacheListErr = listErr
	if _, err := f.reconcile(); !errors.Is(err, listErr) {
		t.Fatalf("Reconcile error = %v, want the list error", err)
	}
	if f.runCreates != 0 {
		t.Errorf("BackupJobs created = %d, want none", f.runCreates)
	}
}
