package backupcontroller

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	cron "github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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

// planRunHoldCeiling bounds how long an unfinished BackupJob holds its Plan.
// Some drivers can leave a run unfinished for good, a Job whose pod never
// schedules or a Velero backup that failed validation; past this age the run
// no longer holds new ones, so it costs at most this long of backups, as
// psmdbRunningCeiling bounds a running dump.
const planRunHoldCeiling = 24 * time.Hour

// maxTicksPerPass bounds the ticks one pass decides, so a Plan that was not
// reconciled for a long time decides its backlog over several short passes.
const maxTicksPerPass = 10000

// maxPendingReports bounds the skip reports kept while their Events cannot be
// created; the oldest is dropped first.
const maxPendingReports = 10

// planEventController is the reportingController of the Plan's Events.
const planEventController = "backup-controller"

// PlanReconciler reconciles a Plan object
type PlanReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader is the manager's uncached reader. A tick past its starting
	// deadline is recorded as skipped, and a run starts under Forbid, only
	// once the apiserver confirms what the cache shows, so a run the cache
	// has not seen yet is neither reported as skipped nor overlapped.
	APIReader client.Reader

	// ReportingInstance identifies this controller instance on the Events it
	// creates.
	ReportingInstance string

	// now overrides the clock; nil means time.Now. Set by unit tests, which
	// derive the name of the run due at a given time.
	now func() time.Time
}

// Reconcile decides the Plan's ticks from its status.schedule record, so a
// tick no pass reached inside its starting window is still decided by the
// next one. A pass writes its decisions, with the conditions they imply, in
// one status update, which fails on a Plan that changed since it was read;
// only then does it create the run it started and the Events it owes, both
// under a deterministic name, so a retry of either is harmless.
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
	sch, err := cron.ParseStandard(p.Spec.Schedule.Cron)
	if err != nil {
		errWrapped := fmt.Errorf("could not parse cron %s: %w", p.Spec.Schedule.Cron, err)
		log.Error(err, "could not parse cron", "cron", p.Spec.Schedule.Cron)
		meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
			Type:    backupsv1alpha1.PlanConditionError,
			Status:  metav1.ConditionTrue,
			Reason:  "InvalidCron",
			Message: errWrapped.Error(),
		})
		meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
			Type:    backupsv1alpha1.PlanConditionReady,
			Status:  metav1.ConditionFalse,
			Reason:  "InvalidSchedule",
			Message: errWrapped.Error(),
		})
		meta.RemoveStatusCondition(&p.Status.Conditions, backupsv1alpha1.PlanConditionRunHeld)
		if err := r.Status().Update(ctx, p); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}
	observed := p.Status.DeepCopy()

	// Clear error condition if cron parsing succeeds
	if condition := meta.FindStatusCondition(p.Status.Conditions, backupsv1alpha1.PlanConditionError); condition != nil && condition.Status == metav1.ConditionTrue {
		meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
			Type:    backupsv1alpha1.PlanConditionError,
			Status:  metav1.ConditionFalse,
			Reason:  "ValidCron",
			Message: "The cron schedule has been successfully parsed",
		})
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
	if d.droppedReports > 0 {
		log.Info("dropping the oldest skip reports, their Events could not be created", "dropped", d.droppedReports)
	}
	p.Status.Schedule = &d.schedule
	// With a run to create or a skip to report, the conditions wait for the
	// outcome, so they never guess whether the run could be created.
	effects := d.schedule.PendingRunTime != nil || len(d.schedule.PendingReports) > 0
	var skipBlocker *backupsv1alpha1.BackupJob
	if !effects {
		skipBlocker = setPlanConditions(p, d, runs, false)
	}
	// Before acting, the update runs even when it changes nothing: it fails
	// on a Plan changed since it was read, so a stale read acts on nothing.
	if effects || !equality.Semantic.DeepEqual(&p.Status, observed) {
		if err := r.Status().Update(ctx, p); err != nil {
			return ctrl.Result{}, err
		}
	}
	var createErr, reportErr error
	if effects {
		recorded := p.Status.DeepCopy()
		// A failed create or report is retried by a requeue rather than by
		// returning the error: the backoff of a returned error soon
		// outgrows the starting deadline and would starve the schedule. A
		// run that cannot be created by its deadline is reported as skipped.
		if createErr = r.createStartedRun(ctx, p); createErr != nil {
			log.Error(createErr, "could not create the started run, retrying until its starting deadline")
		}
		if reportErr = r.reportSkips(ctx, p, now); reportErr != nil {
			log.Error(reportErr, "could not report skipped runs, retrying")
		}
		if createErr == nil && len(d.held) > 0 && p.Spec.ConcurrencyPolicy != backupsv1alpha1.PlanConcurrencyForbid {
			// Under Allow only the pending run held them, and it exists now.
			d.held, d.again = nil, true
		}
		skipBlocker = setPlanConditions(p, d, runs, createErr != nil)
		if !equality.Semantic.DeepEqual(&p.Status, recorded) {
			if err := r.Status().Update(ctx, p); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	requeue := d.requeueAfter(skipBlocker, now)
	if (createErr != nil || reportErr != nil) && (requeue == 0 || requeue > minRequeueDelay) {
		requeue = minRequeueDelay
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// createStartedRun creates the pending run and records it as started. The
// pass's decision has already skipped a run still pending past its starting
// deadline.
func (r *PlanReconciler) createStartedRun(ctx context.Context, p *backupsv1alpha1.Plan) error {
	s := p.Status.Schedule
	if s.PendingRunTime == nil {
		return nil
	}
	job := factory.BackupJob(p, s.PendingRunTime.Time)
	if err := controllerutil.SetControllerReference(p, job, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	s.LastStartedTime, s.PendingRunTime = s.PendingRunTime, nil
	return nil
}

// reportSkips creates the Event of every pending skip report and clears the
// reports once all exist. An Event that exists already was created by an
// earlier pass whose clearing write was lost.
func (r *PlanReconciler) reportSkips(ctx context.Context, p *backupsv1alpha1.Plan, now time.Time) error {
	s := p.Status.Schedule
	for _, report := range s.PendingReports {
		if err := r.Create(ctx, planSkipEvent(p, report, r.ReportingInstance, now)); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	s.PendingReports = nil
	return nil
}

// planSkipEventName names the Event of a series of skipped runs after the
// first of them, as the run itself is named, so the Event of a series is
// created once however often its creation is retried.
func planSkipEventName(p *backupsv1alpha1.Plan, tick time.Time) string {
	return fmt.Sprintf("%s.%d", p.Name, tick.Unix()/60)
}

func planSkipEvent(p *backupsv1alpha1.Plan, report backupsv1alpha1.PlanSkipReport, instance string, now time.Time) *eventsv1.Event {
	tick := report.Time.Time
	run := factory.BackupJob(p, tick).Name
	deadline := tick.Add(startingDeadline).UTC().Format(time.RFC3339)
	note := fmt.Sprintf("run %s scheduled for %s was skipped: it was not started by its starting deadline %s.", run, tick.UTC().Format(time.RFC3339), deadline)
	if report.BackupJob != nil {
		note = fmt.Sprintf("run %s scheduled for %s was skipped: BackupJob %s of this Plan had not finished by its starting deadline %s.", run, tick.UTC().Format(time.RFC3339), report.BackupJob.Name, deadline)
	}
	note += " Runs skipped right after it for the same reason are not reported again; status.schedule.lastSkip counts them."
	return &eventsv1.Event{
		ObjectMeta:          metav1.ObjectMeta{Name: planSkipEventName(p, tick), Namespace: p.Namespace},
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

// planRuns is what a pass knows of the Plan's runs.
type planRuns struct {
	// names holds every BackupJob of the namespace, so a run that exists
	// under a tick's name counts as started whoever created it.
	names map[string]struct{}
	// unfinished holds the BackupJobs the Plan controls that have not
	// finished and are younger than planRunHoldCeiling, oldest first, ties
	// broken by name, so a hold names the same run whatever order the list
	// came in. One made by hand or by another Plan does not hold it.
	unfinished []*backupsv1alpha1.BackupJob
	// confirmed is set when the list came from the apiserver.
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
		if j.Status.Phase == backupsv1alpha1.BackupJobPhaseSucceeded || j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
			continue
		}
		if now.Sub(j.CreationTimestamp.Time) >= planRunHoldCeiling {
			continue
		}
		runs.unfinished = append(runs.unfinished, j)
	}
	slices.SortFunc(runs.unfinished, func(a, b *backupsv1alpha1.BackupJob) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Name, b.Name))
	})
	return runs, nil
}

// planBlocker is the run a due tick is held behind.
type planBlocker struct {
	ref backupsv1alpha1.PlanRunRef
	// job is the BackupJob, nil for the pending run; a held tick is reported
	// behind a pending run only once this pass has created it.
	job *backupsv1alpha1.BackupJob
}

func (b *planBlocker) state() string {
	if b.job == nil {
		return "it was just created"
	}
	return runState(b.job)
}

func (b *planBlocker) ceilingNote() string {
	if b.job == nil {
		return ""
	}
	return " " + holdCeilingNote(b.job)
}

// heldBehind is the run a due tick waits for. Under Forbid it is the oldest
// unfinished one or the pending one. Under Allow only a pending run holds, so
// a run that cannot be created is not replaced by the next one before it is
// reported as skipped.
func heldBehind(p *backupsv1alpha1.Plan, s *backupsv1alpha1.PlanScheduleStatus, runs planRuns) *planBlocker {
	forbid := p.Spec.ConcurrencyPolicy == backupsv1alpha1.PlanConcurrencyForbid
	if forbid && len(runs.unfinished) > 0 {
		j := runs.unfinished[0]
		return &planBlocker{ref: backupsv1alpha1.PlanRunRef{Name: j.Name, UID: j.UID}, job: j}
	}
	if pending := s.PendingRunTime; pending != nil {
		return &planBlocker{ref: backupsv1alpha1.PlanRunRef{Name: factory.BackupJob(p, pending.Time).Name}}
	}
	return nil
}

// scheduleDecision is the outcome of one pass over the Plan's ticks.
type scheduleDecision struct {
	schedule backupsv1alpha1.PlanScheduleStatus
	// held lists the due ticks inside their starting window, oldest first,
	// while blocker holds them.
	held    []time.Time
	blocker *planBlocker
	// next is the first tick after the ones this pass looked at.
	next time.Time
	// capped is set when the pass stopped at maxTicksPerPass, and again when
	// the pass created a run that held ticks it now lets start; either way
	// the next pass follows at once.
	capped, again bool
	// unconfirmed is set when a tick past its deadline has no run in a
	// cached list, which the apiserver must confirm before it is a skip.
	unconfirmed    bool
	droppedReports int
}

// decideSchedule decides every tick of the Plan after status.schedule's
// lastScheduleTime up to now. A tick whose run exists is started; one past
// its starting deadline without a run is skipped; of the ticks inside their
// window the newest starts unless a run holds them, and the older ones are
// superseded by it.
func decideSchedule(p *backupsv1alpha1.Plan, sch cron.Schedule, runs planRuns, now time.Time) scheduleDecision {
	floor := now.Add(-startingDeadline).Truncate(time.Second)
	var s backupsv1alpha1.PlanScheduleStatus
	if p.Status.Schedule == nil {
		// A Plan with no record, new or from before the record existed,
		// starts from the ticks still inside their window.
		s = backupsv1alpha1.PlanScheduleStatus{Cron: p.Spec.Schedule.Cron, LastScheduleTime: metav1.NewTime(floor)}
	} else {
		p.Status.Schedule.DeepCopyInto(&s)
		if s.Cron != p.Spec.Schedule.Cron {
			// The ticks of a new schedule before its window were never
			// due, and a held tick it no longer yields is dropped.
			s.Cron = p.Spec.Schedule.Cron
			if s.LastScheduleTime.Time.Before(floor) {
				s.LastScheduleTime = metav1.NewTime(floor)
			}
		}
	}
	var d scheduleDecision
	if pending := s.PendingRunTime; pending != nil {
		_, exists := runs.names[factory.BackupJob(p, pending.Time).Name]
		switch {
		case exists:
			s.LastStartedTime, s.PendingRunTime = pending, nil
		case !now.Before(pending.Add(startingDeadline)):
			// A run that could not be created by its deadline is skipped.
			if !runs.confirmed {
				return scheduleDecision{unconfirmed: true}
			}
			s.PendingRunTime = nil
			if recordSkip(&s, pending.Time, nil) {
				d.droppedReports++
			}
		}
	}
	d.blocker = heldBehind(p, &s, runs)
	// A schedule without CRON_TZ ticks in the zone of the time it is asked
	// about, and a recorded time reads back in the local zone, so the ticks
	// are taken in the zone of the clock.
	cursor := s.LastScheduleTime.Time.In(now.Location())
	// Ticks that share a run name, under an @every schedule of less than a
	// minute, are one run.
	prev := factory.BackupJob(p, cursor).Name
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
		name := factory.BackupJob(p, tick).Name
		if name == prev {
			continue
		}
		prev = name
		switch _, exists := runs.names[name]; {
		case exists:
			s.LastScheduleTime = metav1.NewTime(tick)
			s.LastStartedTime = s.LastScheduleTime.DeepCopy()
			// A later run supersedes the held ticks and a pending run.
			s.PendingRunTime = nil
			d.held = nil
		case !now.Before(tick.Add(startingDeadline)):
			if !runs.confirmed {
				return scheduleDecision{unconfirmed: true}
			}
			s.LastScheduleTime = metav1.NewTime(tick)
			if recordSkip(&s, tick, blockerAt(d.blocker, tick)) {
				d.droppedReports++
			}
		default:
			d.held = append(d.held, tick)
		}
	}
	if d.capped {
		// The newest due tick may lie past the cap: the next pass starts it.
		d.held = nil
	}
	if len(d.held) > 0 && d.blocker == nil {
		// Under Forbid the apiserver confirms nothing holds the run, so a
		// run the cache has not seen yet is not overlapped.
		if p.Spec.ConcurrencyPolicy == backupsv1alpha1.PlanConcurrencyForbid && !runs.confirmed {
			return scheduleDecision{unconfirmed: true}
		}
		s.LastScheduleTime = metav1.NewTime(d.held[len(d.held)-1])
		s.PendingRunTime = s.LastScheduleTime.DeepCopy()
		d.held = nil
	}
	d.schedule = s
	return d
}

// blockerAt is blocker if it can have held tick: a BackupJob created after
// the tick's starting deadline did not.
func blockerAt(blocker *planBlocker, tick time.Time) *planBlocker {
	if blocker != nil && blocker.job != nil && !blocker.job.CreationTimestamp.Time.Before(tick.Add(startingDeadline)) {
		return nil
	}
	return blocker
}

// recordSkip records tick as skipped behind blocker, nil when nothing held
// it. It continues the latest series when no run started since and the
// blocker is the same, and otherwise starts a series and queues its report.
// It reports whether a pending report was dropped to make room.
func recordSkip(s *backupsv1alpha1.PlanScheduleStatus, tick time.Time, blocker *planBlocker) bool {
	var ref *backupsv1alpha1.PlanRunRef
	if blocker != nil {
		ref = blocker.ref.DeepCopy()
	}
	last := s.LastSkip
	if last != nil && equality.Semantic.DeepEqual(last.BackupJob, ref) && (s.LastStartedTime == nil || !s.LastStartedTime.After(last.LastTime.Time)) {
		last.LastTime = metav1.NewTime(tick)
		last.Count++
		return false
	}
	s.LastSkip = &backupsv1alpha1.PlanSkip{FirstTime: metav1.NewTime(tick), LastTime: metav1.NewTime(tick), Count: 1, BackupJob: ref}
	s.PendingReports = append(s.PendingReports, backupsv1alpha1.PlanSkipReport{Time: metav1.NewTime(tick), BackupJob: ref.DeepCopy()})
	if n := len(s.PendingReports); n > maxPendingReports {
		s.PendingReports = s.PendingReports[n-maxPendingReports:]
		return true
	}
	return false
}

// skipStillHolds returns the BackupJob the latest series of skips was held
// behind while it still holds the Plan, which only a Plan under Forbid is,
// and no run started since.
func skipStillHolds(p *backupsv1alpha1.Plan, runs planRuns) *backupsv1alpha1.BackupJob {
	s := p.Status.Schedule
	skip := s.LastSkip
	if p.Spec.ConcurrencyPolicy != backupsv1alpha1.PlanConcurrencyForbid || skip == nil || skip.BackupJob == nil {
		return nil
	}
	if s.LastStartedTime != nil && s.LastStartedTime.After(skip.LastTime.Time) {
		return nil
	}
	for _, j := range runs.unfinished {
		if j.UID == skip.BackupJob.UID {
			return j
		}
	}
	return nil
}

// setPlanConditions sets RunHeld and Ready from the decision, and returns
// the BackupJob a reported skip was held behind, if any. notCreated is set
// when this pass failed to create the pending run.
func setPlanConditions(p *backupsv1alpha1.Plan, d scheduleDecision, runs planRuns, notCreated bool) *backupsv1alpha1.BackupJob {
	if pending := p.Status.Schedule.PendingRunTime; notCreated && pending != nil {
		// Due ticks wait for the pending run, but no BackupJob holds them.
		meta.RemoveStatusCondition(&p.Status.Conditions, backupsv1alpha1.PlanConditionRunHeld)
		meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
			Type:   backupsv1alpha1.PlanConditionReady,
			Status: metav1.ConditionFalse,
			Reason: backupsv1alpha1.PlanReasonRunNotCreated,
			Message: fmt.Sprintf("BackupJob %s, scheduled for %s, could not be created, see the controller's log; it is retried until %s and skipped if it is not created by then",
				factory.BackupJob(p, pending.Time).Name, pending.UTC().Format(time.RFC3339), pending.Add(startingDeadline).UTC().Format(time.RFC3339)),
		})
		return nil
	}
	if len(d.held) > 0 {
		newest := d.held[len(d.held)-1]
		message := fmt.Sprintf("the run scheduled for %s is held back: BackupJob %s of this Plan has not finished, %s; the run is skipped unless no run of this Plan is unfinished by %s.%s",
			newest.UTC().Format(time.RFC3339), d.blocker.ref.Name, d.blocker.state(), newest.Add(startingDeadline).UTC().Format(time.RFC3339), d.blocker.ceilingNote())
		setHold(p, backupsv1alpha1.PlanReasonPreviousRunActive, message)
		return nil
	}
	if j := skipStillHolds(p, runs); j != nil {
		skip := p.Status.Schedule.LastSkip
		message := fmt.Sprintf("%d run(s) of this Plan were skipped, the first scheduled for %s, because BackupJob %s has not finished, %s; the next run is held as well unless it finishes. %s",
			skip.Count, skip.FirstTime.UTC().Format(time.RFC3339), j.Name, runState(j), holdCeilingNote(j))
		setHold(p, backupsv1alpha1.PlanReasonRunSkipped, message)
		return j
	}
	if d.next.IsZero() && !d.capped {
		meta.RemoveStatusCondition(&p.Status.Conditions, backupsv1alpha1.PlanConditionRunHeld)
		meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
			Type:    backupsv1alpha1.PlanConditionReady,
			Status:  metav1.ConditionFalse,
			Reason:  backupsv1alpha1.PlanReasonNoScheduledRun,
			Message: fmt.Sprintf("the schedule %q has no tick to come, so no run is created", p.Spec.Schedule.Cron),
		})
		return nil
	}
	setScheduled(p)
	return nil
}

// requeueAfter is when the decision next changes: the deadline of a held
// tick, the next tick, or the hold ceiling of a reported skip's BackupJob.
func (d scheduleDecision) requeueAfter(skipBlocker *backupsv1alpha1.BackupJob, now time.Time) time.Duration {
	if d.capped || d.again {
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
		untilCeiling := skipBlocker.CreationTimestamp.Add(planRunHoldCeiling).Sub(now)
		if after == 0 || untilCeiling < after {
			after = untilCeiling
		}
	}
	return after
}

// runState describes where an unfinished run stands. A run with no phase may
// wait on a missing BackupClass or strategy, or a driver may not have set one
// yet; its Ready condition says which.
func runState(j *backupsv1alpha1.BackupJob) string {
	if j.Status.Phase == backupsv1alpha1.BackupJobPhaseEmpty {
		return "no phase yet, see its Ready condition"
	}
	return fmt.Sprintf("phase %s", j.Status.Phase)
}

func holdCeilingNote(j *backupsv1alpha1.BackupJob) string {
	return fmt.Sprintf("It stops holding the Plan %s after it was created, at %s.",
		planRunHoldCeiling, j.CreationTimestamp.Add(planRunHoldCeiling).UTC().Format(time.RFC3339))
}

// setHold records that runs are held, with the reason, and that the Plan is
// not ready.
func setHold(p *backupsv1alpha1.Plan, reason, message string) {
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
		Type:    backupsv1alpha1.PlanConditionRunHeld,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
		Type:    backupsv1alpha1.PlanConditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  backupsv1alpha1.PlanConditionRunHeld,
		Message: message,
	})
}

// setScheduled records that nothing holds the Plan's runs.
func setScheduled(p *backupsv1alpha1.Plan) {
	meta.RemoveStatusCondition(&p.Status.Conditions, backupsv1alpha1.PlanConditionRunHeld)
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
		Type:    backupsv1alpha1.PlanConditionReady,
		Status:  metav1.ConditionTrue,
		Reason:  "Scheduled",
		Message: "runs are created on schedule",
	})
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
