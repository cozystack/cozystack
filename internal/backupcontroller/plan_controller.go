package backupcontroller

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	cron "github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/factory"
)

const (
	minRequeueDelay     = 30 * time.Second
	startingDeadline    = 300 * time.Second
)

// planRunHoldCeiling bounds how long an unfinished BackupJob holds its Plan:
// some drivers can leave a run unfinished for good, and psmdbRunningCeiling
// bounds a running dump the same way.
const planRunHoldCeiling = 24 * time.Hour

// maxTicksPerPass bounds the work of one pass after a long outage; the next
// pass carries on.
const maxTicksPerPass = 10000

const planEventController = "backup-controller"

// PlanReconciler reconciles a Plan object
type PlanReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader is the manager's uncached reader: a skip is reported, and a
	// run starts under Forbid, only on its list, so a run the cache has not
	// seen yet is neither reported as skipped nor overlapped.
	APIReader client.Reader

	// ReportingInstance names this instance on the Events it creates.
	ReportingInstance string

	// now overrides the clock in unit tests.
	now func() time.Time
}

// Reconcile decides the ticks after status.lastScheduleTime, as a CronJob
// does, so a tick no pass reached in its starting window is still decided.
// It creates the run and the skip Events first, under deterministic names so
// a retry repeats nothing, and only then moves lastScheduleTime past them.
func (r *PlanReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	log.V(2).Info("reconciling")

	p := &backupsv1alpha1.Plan{}

	if err := r.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: req.Name}, p); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(3).Info("Plan not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	now := time.Now()
	if r.now != nil {
		now = r.now()
	}
	observed := p.Status.DeepCopy()
	sch, err := cron.ParseStandard(p.Spec.Schedule.Cron)
	if err != nil {
		errWrapped := fmt.Errorf("could not parse cron %s: %w", p.Spec.Schedule.Cron, err)
		log.Error(err, "could not parse cron", "cron", p.Spec.Schedule.Cron)
		setPlanCondition(p, now, backupsv1alpha1.PlanConditionError, metav1.ConditionTrue, "InvalidCron", errWrapped.Error())
		setPlanCondition(p, now, backupsv1alpha1.PlanConditionReady, metav1.ConditionFalse, "InvalidSchedule", errWrapped.Error())
		meta.RemoveStatusCondition(&p.Status.Conditions, backupsv1alpha1.PlanConditionRunHeld)
		return ctrl.Result{}, r.writeStatus(ctx, p, observed)
	}
	if c := meta.FindStatusCondition(p.Status.Conditions, backupsv1alpha1.PlanConditionError); c != nil && c.Status == metav1.ConditionTrue {
		setPlanCondition(p, now, backupsv1alpha1.PlanConditionError, metav1.ConditionFalse, "ValidCron", "The cron schedule has been successfully parsed")
	}

	runs, err := listPlanRuns(ctx, r.Client, p, now, false)
	if err != nil {
		return ctrl.Result{}, err
	}
	d := decideSchedule(p, sch, runs, now)
	if d.unconfirmed {
		if runs, err = listPlanRuns(ctx, r.APIReader, p, now, true); err != nil {
			return ctrl.Result{}, err
		}
		d = decideSchedule(p, sch, runs, now)
	}

	// Failures are retried on a short requeue: the backoff of a returned
	// error soon outgrows the starting deadline. The reports after a failed
	// one wait for it, since a retry may attribute their ticks differently.
	// A report the API server refuses for good is dropped.
	reported, failed := 0, false
	for _, e := range d.events {
		err := r.Create(ctx, planSkipEvent(p, e, r.ReportingInstance, now))
		if err != nil && !apierrors.IsAlreadyExists(err) {
			if !apierrors.IsInvalid(err) && !apierrors.IsForbidden(err) {
				log.Error(err, "could not report skipped runs, retrying", "event", e.name)
				failed = true
				break
			}
			log.Error(err, "dropping a skip report the API server refuses", "event", e.name)
		}
		reported++
	}
	var createErr error
	if d.start != nil {
		job := factory.BackupJob(p, *d.start)
		if createErr = controllerutil.SetControllerReference(p, job, r.Scheme); createErr == nil {
			if createErr = r.Create(ctx, job); apierrors.IsAlreadyExists(createErr) {
				createErr = nil
			}
		}
		if createErr != nil {
			log.Error(createErr, "could not create the due run, retrying until its starting deadline")
			failed = true
		}
	}

	p.Status.LastScheduleTime = &metav1.Time{Time: d.settled(reported, createErr == nil)}
	skipBlocker := setPlanConditions(p, d, createErr, now)
	if err := r.writeStatus(ctx, p, observed); err != nil {
		return ctrl.Result{}, err
	}
	requeue := d.requeueAfter(skipBlocker, now)
	if failed && (requeue == 0 || requeue > minRequeueDelay || d.capped) {
		// A capped pass held back by a failure would walk the same backlog
		// again at once.
		requeue = minRequeueDelay
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func (r *PlanReconciler) writeStatus(ctx context.Context, p *backupsv1alpha1.Plan, observed *backupsv1alpha1.PlanStatus) error {
	if equality.Semantic.DeepEqual(&p.Status, observed) {
		return nil
	}
	return r.Status().Update(ctx, p)
}

// planEventName is the Plan's name, cut so that with suffix it stays a DNS
// subdomain.
func planEventName(p *backupsv1alpha1.Plan, suffix string) string {
	name := p.Name
	if limit := 253 - len(suffix); len(name) > limit {
		name = strings.TrimRight(name[:limit], "-.")
	}
	return name + suffix
}

// planHeldEventName names the one Event of the runs skipped behind the
// BackupJob with uid; while the API server keeps it, later skips and retries
// find it rather than add another.
func planHeldEventName(p *backupsv1alpha1.Plan, uid types.UID) string {
	id := strings.ReplaceAll(string(uid), "-", "")
	return planEventName(p, ".h"+id[:min(len(id), 12)])
}

// planMissedEventName names the Event of runs nothing held, after the first.
func planMissedEventName(p *backupsv1alpha1.Plan, first time.Time) string {
	return planEventName(p, fmt.Sprintf(".m%d", first.Unix()/60))
}

// skipEvent reports runs skipped behind one BackupJob, or a series of runs
// skipped behind none in one pass.
type skipEvent struct {
	name        string
	first, last time.Time
	count       int
	blocker     *backupsv1alpha1.BackupJob
}

func planSkipEvent(p *backupsv1alpha1.Plan, e skipEvent, instance string, now time.Time) *eventsv1.Event {
	run, at := factory.BackupJob(p, e.first).Name, e.first.UTC().Format(time.RFC3339)
	deadline := e.first.Add(startingDeadline).UTC().Format(time.RFC3339)
	note := fmt.Sprintf("run %s scheduled for %s was skipped: it was not started by its starting deadline %s.", run, at, deadline)
	switch {
	case e.blocker != nil:
		note = fmt.Sprintf("run %s scheduled for %s was skipped: BackupJob %s of this Plan had not finished by its starting deadline %s. Runs skipped behind it later are not reported by another event while this one is kept.",
			run, at, e.blocker.Name, deadline)
	case e.count > 1:
		note = fmt.Sprintf("%d runs scheduled from %s to %s were skipped: none was started by its starting deadline, %s for the first, run %s.",
			e.count, at, e.last.UTC().Format(time.RFC3339), deadline, run)
	}
	return &eventsv1.Event{
		ObjectMeta:          metav1.ObjectMeta{Name: e.name, Namespace: p.Namespace},
		EventTime:           metav1.NewMicroTime(now),
		ReportingController: planEventController,
		ReportingInstance:   instance,
		Action:              "SkipRun",
		Reason:              backupsv1alpha1.PlanReasonRunSkipped,
		Type:                corev1.EventTypeWarning,
		Regarding: corev1.ObjectReference{
			APIVersion: backupsv1alpha1.GroupVersion.String(),
			Kind:       "Plan",
			Namespace:  p.Namespace,
			Name:       p.Name,
			UID:        p.UID,
		},
		Note: note,
	}
}

// startedFor reports whether a run started for tick: one under its name, or
// a run of the Plan created in its window, for it or a later tick, even if
// the record of that start was lost.
func (runs planRuns) startedFor(p *backupsv1alpha1.Plan, tick time.Time) bool {
	if _, exists := runs.names[factory.BackupJob(p, tick).Name]; exists {
		return true
	}
	return slices.ContainsFunc(runs.created, func(c time.Time) bool { return !c.Before(tick) && c.Before(tick.Add(startingDeadline)) })
}

// planRuns is what a pass knows of the Plan's runs.
type planRuns struct {
	// names holds every BackupJob of the namespace: a run under a tick's
	// name counts as started whoever created it.
	names map[string]struct{}
	// created holds when each run of the Plan was created.
	created []time.Time
	// unfinished holds the Plan's runs not finished and younger than
	// planRunHoldCeiling, oldest first, ties by name, so the hold names the
	// same run whatever order the list came in.
	unfinished []*backupsv1alpha1.BackupJob
	// confirmed is set for a list from the apiserver.
	confirmed bool
}

func listPlanRuns(ctx context.Context, reader client.Reader, p *backupsv1alpha1.Plan, now time.Time, confirmed bool) (planRuns, error) {
	jobs := &backupsv1alpha1.BackupJobList{}
	if err := reader.List(ctx, jobs, client.InNamespace(p.Namespace)); err != nil {
		return planRuns{}, err
	}
	runs := planRuns{names: make(map[string]struct{}, len(jobs.Items)), confirmed: confirmed}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		runs.names[j.Name] = struct{}{}
		if !metav1.IsControlledBy(j, p) {
			continue
		}
		runs.created = append(runs.created, j.CreationTimestamp.Time)
		finished := j.Status.Phase == backupsv1alpha1.BackupJobPhaseSucceeded || j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed
		if !finished && now.Sub(j.CreationTimestamp.Time) < planRunHoldCeiling {
			runs.unfinished = append(runs.unfinished, j)
		}
	}
	slices.SortFunc(runs.unfinished, func(a, b *backupsv1alpha1.BackupJob) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Name, b.Name))
	})
	return runs, nil
}

// decidedTick is a tick a pass started, or skipped with the index of the
// Event reporting it.
type decidedTick struct {
	tick  time.Time
	event int
}

// scheduleDecision is the outcome of one pass over the Plan's ticks.
type scheduleDecision struct {
	from   time.Time
	ticks  []decidedTick
	events []skipEvent
	// held are the due ticks in their starting window that blocker holds.
	held []time.Time
	// blocker is, under Forbid, the oldest unfinished run of the Plan.
	blocker *backupsv1alpha1.BackupJob
	// start is the tick whose run the pass creates.
	start *time.Time
	// next is the first tick to come.
	next time.Time
	// capped is set when the pass stopped at maxTicksPerPass.
	capped bool
	// unconfirmed asks for the apiserver's list before a skip or a start
	// under Forbid.
	unconfirmed bool
}

// planScheduleFrom is the time to decide ticks after: the record, but no
// earlier than the start of the current starting window when there is none
// or the spec changed since the conditions were set, so the ticks of an
// edited or unparsable schedule before the window were never due.
func planScheduleFrom(p *backupsv1alpha1.Plan, now time.Time) time.Time {
	floor := now.Add(-startingDeadline).Truncate(time.Second)
	recorded := p.Status.LastScheduleTime
	if recorded == nil {
		return floor
	}
	if ready := meta.FindStatusCondition(p.Status.Conditions, backupsv1alpha1.PlanConditionReady); (ready == nil || ready.ObservedGeneration != p.Generation) && recorded.Time.Before(floor) {
		return floor
	}
	return recorded.Time
}

// decideSchedule decides the ticks after planScheduleFrom up to now: started
// when their run exists or a run of the Plan was created in their window,
// skipped past their deadline otherwise, and of those still in their window
// the newest starts unless a run holds them.
func decideSchedule(p *backupsv1alpha1.Plan, sch cron.Schedule, runs planRuns, now time.Time) scheduleDecision {
	forbid := p.Spec.ConcurrencyPolicy == backupsv1alpha1.PlanConcurrencyForbid
	d := scheduleDecision{from: planScheduleFrom(p, now)}
	if forbid && len(runs.unfinished) > 0 {
		d.blocker = runs.unfinished[0]
	}
	// A schedule without CRON_TZ ticks in the zone of the time it is given,
	// and a recorded time reads back in the local zone.
	cursor := d.from.In(now.Location())
	for n := 0; ; n++ {
		if n == maxTicksPerPass {
			d.capped = true
			break
		}
		tick := sch.Next(cursor)
		if tick.IsZero() || tick.After(now) {
			d.next = tick
			break
		}
		cursor = tick
		switch {
		case runs.startedFor(p, tick):
			d.ticks = append(d.ticks, decidedTick{tick: tick, event: -1})
			d.held = nil
		case !now.Before(tick.Add(startingDeadline)):
			if !runs.confirmed {
				return scheduleDecision{unconfirmed: true}
			}
			d.skip(p, tick)
		default:
			d.held = append(d.held, tick)
		}
	}
	if d.capped {
		// The starting window lies past the cap of a long backlog, or of one
		// held back by a report that keeps failing: its ticks are taken on
		// their own, so neither holds back the due run.
		d.held = nil
		for tick := sch.Next(now.Add(-startingDeadline)); !tick.IsZero() && !tick.After(now); tick = sch.Next(tick) {
			if d.held = append(d.held, tick); runs.startedFor(p, tick) {
				d.held = nil
			}
		}
	}
	if len(d.held) > 0 && d.blocker == nil {
		if forbid && !runs.confirmed {
			return scheduleDecision{unconfirmed: true}
		}
		d.start, d.held = &d.held[len(d.held)-1], nil
	}
	return d
}

// skip records tick as skipped, behind the blocker only if it was created
// before the tick's deadline. Skips behind one BackupJob share its Event, and
// skips behind none that follow one another in the pass share one too.
func (d *scheduleDecision) skip(p *backupsv1alpha1.Plan, tick time.Time) {
	blocker := d.blocker
	if blocker != nil && !blocker.CreationTimestamp.Time.Before(tick.Add(startingDeadline)) {
		blocker = nil
	}
	name := planMissedEventName(p, tick)
	if blocker != nil {
		name = planHeldEventName(p, blocker.UID)
	} else if n := len(d.ticks); n > 0 && d.ticks[n-1].event >= 0 && d.events[d.ticks[n-1].event].blocker == nil {
		name = d.events[d.ticks[n-1].event].name
	}
	i := slices.IndexFunc(d.events, func(e skipEvent) bool { return e.name == name })
	if i < 0 {
		d.events = append(d.events, skipEvent{name: name, first: tick, blocker: blocker})
		i = len(d.events) - 1
	}
	d.events[i].last = tick
	d.events[i].count++
	d.ticks = append(d.ticks, decidedTick{tick: tick, event: i})
}

// settled is the time the record moves to: past the decided ticks up to the
// first whose Event was not created, then past the started tick if its run
// was created and no tick before it is left undecided.
func (d scheduleDecision) settled(reported int, created bool) time.Time {
	settled := d.from
	for _, t := range d.ticks {
		if t.event >= reported {
			return settled
		}
		settled = t.tick
	}
	if d.start != nil && created && !d.capped {
		settled = *d.start
	}
	return settled
}

// setPlanCondition sets a condition for the Plan's current spec.
func setPlanCondition(p *backupsv1alpha1.Plan, now time.Time, conditionType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: p.Generation,
		LastTransitionTime: metav1.NewTime(now),
	})
}

// setPlanConditions sets RunHeld and Ready, and returns the BackupJob a
// reported skip was held behind, if any.
func setPlanConditions(p *backupsv1alpha1.Plan, d scheduleDecision, createErr error, now time.Time) *backupsv1alpha1.BackupJob {
	hold := func(reason string, j *backupsv1alpha1.BackupJob, what string) {
		message := fmt.Sprintf("%s: BackupJob %s of this Plan has not finished, %s. It stops holding the Plan %s after it was created, at %s.",
			what, j.Name, runState(j), planRunHoldCeiling, j.CreationTimestamp.Add(planRunHoldCeiling).UTC().Format(time.RFC3339))
		setPlanCondition(p, now, backupsv1alpha1.PlanConditionRunHeld, metav1.ConditionTrue, reason, message)
		setPlanCondition(p, now, backupsv1alpha1.PlanConditionReady, metav1.ConditionFalse, reason, message)
	}
	prev := meta.FindStatusCondition(p.Status.Conditions, backupsv1alpha1.PlanConditionRunHeld)
	j := d.blocker
	switch {
	case createErr != nil:
		setPlanCondition(p, now, backupsv1alpha1.PlanConditionReady, metav1.ConditionFalse, backupsv1alpha1.PlanReasonRunNotCreated,
			fmt.Sprintf("BackupJob %s, scheduled for %s, could not be created, see the controller's log; it is retried until %s and skipped if it is not created by then",
				factory.BackupJob(p, *d.start).Name, d.start.UTC().Format(time.RFC3339), d.start.Add(startingDeadline).UTC().Format(time.RFC3339)))
	case len(d.held) > 0:
		newest := d.held[len(d.held)-1]
		hold(backupsv1alpha1.PlanReasonPreviousRunActive, j, fmt.Sprintf("the run scheduled for %s is held back unless no run of this Plan is unfinished by %s",
			newest.UTC().Format(time.RFC3339), newest.Add(startingDeadline).UTC().Format(time.RFC3339)))
		return nil
	case j != nil && !slices.ContainsFunc(d.ticks, func(t decidedTick) bool { return t.event < 0 }) &&
		(slices.ContainsFunc(d.events, func(e skipEvent) bool { return e.blocker == j }) ||
			// A skip reported earlier holds while its run, unfinished since
			// the Plan was first held, still holds and no later run started.
			prev != nil && prev.Reason == backupsv1alpha1.PlanReasonRunSkipped && !j.CreationTimestamp.Time.After(prev.LastTransitionTime.Time)):
		hold(backupsv1alpha1.PlanReasonRunSkipped, j, "a run of this Plan was skipped and the next is held as well")
		return j
	case d.next.IsZero() && !d.capped:
		setPlanCondition(p, now, backupsv1alpha1.PlanConditionReady, metav1.ConditionFalse, backupsv1alpha1.PlanReasonNoScheduledRun,
			fmt.Sprintf("the schedule %q has no tick to come, so no run is created", p.Spec.Schedule.Cron))
	default:
		setPlanCondition(p, now, backupsv1alpha1.PlanConditionReady, metav1.ConditionTrue, "Scheduled", "runs are created on schedule")
	}
	meta.RemoveStatusCondition(&p.Status.Conditions, backupsv1alpha1.PlanConditionRunHeld)
	return nil
}

// requeueAfter is when the decision next changes: the deadline of the oldest
// held tick, the next tick, or the hold ceiling of a reported skip's run.
func (d scheduleDecision) requeueAfter(skipBlocker *backupsv1alpha1.BackupJob, now time.Time) time.Duration {
	if d.capped {
		return time.Second
	}
	if len(d.held) > 0 {
		return min(minRequeueDelay, d.held[0].Add(startingDeadline).Sub(now)+time.Second)
	}
	var after time.Duration
	if !d.next.IsZero() {
		after = d.next.Sub(now)
	}
	if skipBlocker != nil {
		if untilCeiling := skipBlocker.CreationTimestamp.Add(planRunHoldCeiling).Sub(now); after == 0 || untilCeiling < after {
			after = untilCeiling
		}
	}
	return after
}

// runState describes where an unfinished run stands; one with no phase may
// wait on a missing BackupClass or strategy, which its Ready condition says.
func runState(j *backupsv1alpha1.BackupJob) string {
	if j.Status.Phase == backupsv1alpha1.BackupJobPhaseEmpty {
		return "no phase yet, see its Ready condition"
	}
	return fmt.Sprintf("phase %s", j.Status.Phase)
}

// SetupWithManager registers our controller with the Manager and sets up watches.
func (r *PlanReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.APIReader = mgr.GetAPIReader()
	if r.ReportingInstance == "" {
		hostname, err := os.Hostname()
		if err != nil {
			return fmt.Errorf("name this instance on its Events: %w", err)
		}
		r.ReportingInstance = hostname
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&backupsv1alpha1.Plan{}).
		Owns(&backupsv1alpha1.BackupJob{}).
		Complete(r)
}
