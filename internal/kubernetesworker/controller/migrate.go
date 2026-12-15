package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	cozyv1alpha1 "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	RendererAnnotation = config.RendererAnnotation
	// MigrationAnnotation on a pool HelmRelease says why the migration left
	// it without a class; it is removed once the pool has one, however the
	// class got there.
	MigrationAnnotation = "workerclasses.cozystack.io/migration"
	// RenderedByLabel is the label Flux puts on objects a HelmRelease renders, with
	// the HelmRelease name (BuildPostRenderers calls NewOriginLabels in
	// helm-controller v1.5.0, https://github.com/fluxcd/helm-controller/blob/v1.5.0/internal/postrender/common_renderer.go).
	RenderedByLabel = "helm.toolkit.fluxcd.io/name"
)

var machineDeployments = schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta1", Kind: "MachineDeploymentList"}

// Migrator moves a pool without a class onto the class that renders exactly
// the OS settings it renders now, the stored ones or the chart defaults where
// it stores none, then removes the stored settings from the pool. It
// moves a pool only once the class-aware chart renders it: an earlier chart
// ignores workerClassName and would fill its own defaults where the settings
// were, replacing the pool's workers.
type Migrator struct {
	client.Client
	Reader       client.Reader
	Recorder     events.EventRecorder
	Platform     string
	PlatformSpec *cozyv1alpha1.WorkerClassSpec
}

func (m *Migrator) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	hr := &helmv2.HelmRelease{}
	if err := m.Reader.Get(ctx, req.NamespacedName, hr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !hr.DeletionTimestamp.IsZero() || hr.Labels[appsv1alpha1.ApplicationKindLabel] != "KubernetesNodes" || config.MigrationHeld(hr.Annotations) {
		return ctrl.Result{}, nil
	}
	// A parent chart rendering this HelmRelease would drop a class written
	// here on its next upgrade.
	if _, rendered := hr.Labels[RenderedByLabel]; rendered {
		return ctrl.Result{}, nil
	}
	dependencies := &dependencyReader{Reader: m.Reader, seen: map[string]dependency{}}
	resolver := &Reconciler{Reader: dependencies}
	current, err := resolver.effectiveClass(ctx, hr)
	if err != nil {
		// A pool already on a class has nothing to migrate.
		if inlineClass(hr) != "" {
			return ctrl.Result{RequeueAfter: time.Minute}, m.clearRefusal(ctx, hr)
		}
		return ctrl.Result{RequeueAfter: time.Minute}, m.refuse(ctx, hr, "ValuesReferences", err.Error())
	}
	if current != "" {
		if err = m.clearRefusal(ctx, hr); err != nil {
			return ctrl.Result{}, err
		}
	}
	ready := apimeta.FindStatusCondition(hr.Status.Conditions, meta.ReadyCondition)
	if ready == nil || ready.Status != metav1.ConditionTrue || hr.Status.ObservedGeneration != hr.Generation {
		return ctrl.Result{}, nil
	}
	if current != "" {
		return m.pinChartDefaults(ctx, hr, resolver)
	}
	if proceed, result, err := m.waitForServedChart(ctx, hr); !proceed {
		return result, err
	}
	marked, err := m.renderedByThisChart(ctx, hr)
	if err != nil || !marked {
		return ctrl.Result{RequeueAfter: time.Minute}, err
	}
	values := map[string]any{}
	if hr.Spec.Values != nil {
		// effectiveClass above refused values that are not an object.
		if err = json.Unmarshal(hr.Spec.Values.Raw, &values); err != nil {
			return ctrl.Result{}, err
		}
	}
	references := hr.DeepCopy()
	references.Spec.Values = nil
	fromReferences, err := resolver.effectiveValues(ctx, references)
	if err != nil {
		return ctrl.Result{RequeueAfter: time.Minute}, m.refuse(ctx, hr, "ValuesReferences", err.Error())
	}
	if fields := resolutionInputs(fromReferences); len(fields) > 0 {
		return ctrl.Result{RequeueAfter: time.Minute}, m.refuse(ctx, hr, "ReferencedOSSettings", fmt.Sprintf("%s comes from valuesFrom (%s); move those fields into inline values and remove them from the reference before migrating", strings.Join(fields, ", "), referenceNames(hr)))
	}
	effective, err := resolver.effectiveValues(ctx, hr)
	if err != nil {
		return ctrl.Result{RequeueAfter: time.Minute}, m.refuse(ctx, hr, "ValuesReferences", err.Error())
	}
	legacyName, spec, _, err := config.LegacyClass(effective)
	remove := config.OSSettings(values)
	if err != nil {
		return ctrl.Result{RequeueAfter: time.Minute}, m.refuse(ctx, hr, "Unresolvable", err.Error())
	}
	name, err := m.classFor(ctx, legacyName, spec)
	if err != nil {
		var refused refusal
		if asRefusal(err, &refused) {
			return ctrl.Result{RequeueAfter: time.Minute}, m.refuse(ctx, hr, refused.reason, refused.message)
		}
		return ctrl.Result{}, err
	}
	class := &cozyv1alpha1.WorkerClass{}
	if err = m.Reader.Get(ctx, types.NamespacedName{Name: name}, class); err != nil {
		// Deleted after classFor: the next pass creates it again.
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	if !equality.Semantic.DeepEqual(class.Spec, *spec) || !class.DeletionTimestamp.IsZero() {
		return ctrl.Result{RequeueAfter: time.Minute}, m.refuse(ctx, hr, "ClassChanged", fmt.Sprintf("WorkerClass %s was changed or deleted before the pool could move onto it", name))
	}
	if !controllerutil.ContainsFinalizer(class, Finalizer) {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	for _, field := range remove {
		object, member, nested := strings.Cut(field, ".")
		if !nested {
			delete(values, object)
			continue
		}
		if parent, ok := values[object].(map[string]any); ok {
			delete(parent, member)
		}
	}
	values[config.ClassField] = name
	pinnedDefaults(values, values)
	raw, err := json.Marshal(values)
	if err != nil {
		return ctrl.Result{}, err
	}
	patch := client.MergeFromWithOptions(hr.DeepCopy(), client.MergeFromWithOptimisticLock{})
	hr.Spec.Values = &apiextensionsv1.JSON{Raw: raw}
	delete(hr.Annotations, MigrationAnnotation)
	unchanged, err := dependencies.unchanged(ctx)
	if err != nil || !unchanged {
		return ctrl.Result{RequeueAfter: time.Second}, err
	}
	fresh := &helmv2.HelmRelease{}
	if err = m.Reader.Get(ctx, client.ObjectKeyFromObject(hr), fresh); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if config.MigrationHeld(fresh.Annotations) {
		return ctrl.Result{}, nil
	}
	if proceed, result, err := m.waitForServedChart(ctx, fresh); !proceed {
		return result, err
	}
	// A conflict returns the error, and the retry reads the pool again.
	if err = m.Patch(ctx, hr, patch); err != nil {
		return ctrl.Result{}, err
	}
	m.Recorder.Eventf(hr, nil, corev1.EventTypeNormal, "Migrated", "ClassifyPool", "moved onto WorkerClass %s, which carries the OS settings the pool rendered", name)
	// Until the pool referenced it, nothing held the class: one deleted
	// between the checks above and the patch is created again, under the same
	// content-hashed name.
	if err = m.Reader.Get(ctx, types.NamespacedName{Name: name}, &cozyv1alpha1.WorkerClass{}); apierrors.IsNotFound(err) {
		err = m.Create(ctx, &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: *spec})
		if apierrors.IsAlreadyExists(err) {
			err = nil
		}
	}
	return ctrl.Result{}, err
}

// pinnedDefaults writes into values the chart defaults for the version and
// substrate a pool's effective values do not hold, and names them. Such a
// pool rendered those defaults; a class fixes its Talos release, and a later
// default Kubernetes minor outside that release's support would fail the
// pool's render.
func pinnedDefaults(values, effective map[string]any) []string {
	var pinned []string
	for _, field := range []string{"version", "substrate"} {
		if _, stored := effective[field]; stored {
			continue
		}
		values[field] = map[string]any{"version": config.DefaultKubernetesVersion(), "substrate": config.DefaultSubstrate}[field]
		pinned = append(pinned, field)
	}
	return pinned
}

// pinChartDefaults writes the version and substrate a pool with a class
// rendered from chart defaults, once the chart revision and the defaults it
// rendered from are the controller's, so the value written is the value
// rendered and the render does not change.
func (m *Migrator) pinChartDefaults(ctx context.Context, hr *helmv2.HelmRelease, resolver *Reconciler) (ctrl.Result, error) {
	applied, err := m.appliedServedChart(ctx, hr)
	var refused refusal
	if asRefusal(err, &refused) {
		return ctrl.Result{}, nil
	}
	if err != nil || !applied {
		return ctrl.Result{RequeueAfter: time.Minute}, err
	}
	marked, err := m.renderedByThisChart(ctx, hr)
	if err != nil || !marked {
		return ctrl.Result{RequeueAfter: time.Minute}, err
	}
	effective, err := resolver.effectiveValues(ctx, hr)
	if err != nil {
		return ctrl.Result{RequeueAfter: time.Minute}, err
	}
	values := map[string]any{}
	if hr.Spec.Values != nil {
		if err = json.Unmarshal(hr.Spec.Values.Raw, &values); err != nil {
			return ctrl.Result{}, nil
		}
	}
	pinned := pinnedDefaults(values, effective)
	if len(pinned) == 0 {
		return ctrl.Result{}, nil
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return ctrl.Result{}, err
	}
	patch := client.MergeFromWithOptions(hr.DeepCopy(), client.MergeFromWithOptimisticLock{})
	hr.Spec.Values = &apiextensionsv1.JSON{Raw: raw}
	if err = m.Patch(ctx, hr, patch); err != nil {
		return ctrl.Result{}, err
	}
	written := make([]string, 0, len(pinned))
	for _, field := range pinned {
		written = append(written, fmt.Sprintf("%s %v", field, values[field]))
	}
	m.Recorder.Eventf(hr, nil, corev1.EventTypeNormal, "Pinned", "PinChartDefaults", "wrote %s, which the pool rendered from the chart defaults, so a later default does not move it under its class", strings.Join(written, " and "))
	return ctrl.Result{}, nil
}

// waitForServedChart reports whether the migration may go on, and otherwise
// the result the reconcile ends with.
func (m *Migrator) waitForServedChart(ctx context.Context, hr *helmv2.HelmRelease) (bool, ctrl.Result, error) {
	applied, err := m.appliedServedChart(ctx, hr)
	var refused refusal
	if asRefusal(err, &refused) {
		return false, ctrl.Result{RequeueAfter: time.Minute}, m.refuse(ctx, hr, refused.reason, refused.message)
	}
	if err != nil || !applied {
		return false, ctrl.Result{RequeueAfter: time.Minute}, err
	}
	return true, ctrl.Result{}, nil
}

// appliedServedChart reports whether helm-controller deployed the chart
// revision the pool's artifact serves now. A new revision leaves the
// generation unchanged, so Ready and observedGeneration alone can describe a
// MachineDeployment from the previous chart, whose template names the first
// classed render would then refuse.
func (m *Migrator) appliedServedChart(ctx context.Context, hr *helmv2.HelmRelease) (bool, error) {
	ref := hr.Spec.ChartRef
	if ref == nil || ref.Kind != "ExternalArtifact" {
		return false, refusal{"UntracedChart", "the chart does not come from an ExternalArtifact chartRef, so the controller cannot tell which chart revision rendered the MachineDeployment"}
	}
	namespace := ref.Namespace
	if namespace == "" {
		namespace = hr.Namespace
	}
	ea := &sourcev1.ExternalArtifact{}
	if err := m.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, ea); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if ea.Status.Artifact == nil {
		return false, nil
	}
	latest := hr.Status.History.Latest()
	if latest == nil || latest.Status != "deployed" {
		return false, nil
	}
	revision := ea.Status.Artifact.Revision
	if !strings.Contains(revision, ":") {
		return false, refusal{"UntracedChart", fmt.Sprintf("ExternalArtifact %s/%s serves revision %q without a digest, so the controller cannot tell which revision the HelmRelease deployed", namespace, ref.Name, revision)}
	}
	// helm-controller records the digest alone when the tag before "@" is a
	// semantic version, and the whole revision otherwise; the platform's
	// artifacts are latest@<digest>. Mirrors mutateChartWithSourceRevision
	// and parseSemverFromTag of helm-controller v1.5.0:
	// https://github.com/fluxcd/helm-controller/blob/v1.5.0/internal/controller/helmrelease_controller.go
	if tag, digest, tagged := strings.Cut(revision, "@"); tagged {
		if _, err := semver.NewVersion(strings.ReplaceAll(tag, "_", "+")); err == nil {
			revision = digest
		}
	}
	return hr.Status.LastAttemptedRevisionDigest == revision, nil
}

// renderedByThisChart reports whether the pool's MachineDeployment carries
// the marker the class-aware chart writes, from the worker defaults this
// controller resolves classes with. A chart revision with other defaults, as
// while an upgrade has updated only one of the two, rendered the pool from
// values the class would not carry.
func (m *Migrator) renderedByThisChart(ctx context.Context, hr *helmv2.HelmRelease) (bool, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(machineDeployments)
	if err := m.Reader.List(ctx, list, client.InNamespace(hr.Namespace), client.MatchingLabels{RenderedByLabel: hr.Name}); err != nil {
		return false, err
	}
	if len(list.Items) != 1 {
		return false, nil
	}
	annotations := list.Items[0].GetAnnotations()
	return annotations[RendererAnnotation] == "class-aware" && annotations[config.DefaultsAnnotation] == config.DefaultsDigest(), nil
}

// classFor is the platform class when the live one carries exactly spec,
// otherwise the legacy class of that name, created if absent.
func (m *Migrator) classFor(ctx context.Context, legacyName string, spec *cozyv1alpha1.WorkerClassSpec) (string, error) {
	if m.Platform != "" && equality.Semantic.DeepEqual(*spec, *m.PlatformSpec) {
		live := &cozyv1alpha1.WorkerClass{}
		err := m.Reader.Get(ctx, types.NamespacedName{Name: m.Platform}, live)
		if err == nil {
			if !equality.Semantic.DeepEqual(live.Spec, *spec) {
				return "", refusal{"PlatformClassCollision", fmt.Sprintf("WorkerClass %s is not the class the platform generated under that name; delete or rename it", m.Platform)}
			}
			if !live.DeletionTimestamp.IsZero() {
				return "", refusal{"PlatformClassDeleting", fmt.Sprintf("WorkerClass %s, the platform class this pool's settings match, is deleting; change platform.talos so the migration moves the pool onto a legacy class instead", m.Platform)}
			}
			return m.Platform, nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return "", err
		}
	}
	live := &cozyv1alpha1.WorkerClass{}
	err := m.Reader.Get(ctx, types.NamespacedName{Name: legacyName}, live)
	if apierrors.IsNotFound(err) {
		err = m.Create(ctx, &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: legacyName}, Spec: *spec})
		if apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("WorkerClass %s was created concurrently; checking it again", legacyName)
		}
		// A spec the API server refuses is refused again on every retry.
		if apierrors.IsInvalid(err) {
			return "", refusal{"InvalidClass", fmt.Sprintf("the API server refuses WorkerClass %s with the settings the pool stores: %v", legacyName, err)}
		}
		return legacyName, err
	}
	if err != nil {
		return "", err
	}
	if !equality.Semantic.DeepEqual(live.Spec, *spec) {
		return "", refusal{"ClassCollision", fmt.Sprintf("WorkerClass %s exists with other settings than the pool stores; rename that class so the pool can be moved", legacyName)}
	}
	if !live.DeletionTimestamp.IsZero() {
		return "", refusal{"ClassDeleting", fmt.Sprintf("WorkerClass %s, which carries the pool's settings, is deleting", legacyName)}
	}
	return legacyName, nil
}

type refusal struct{ reason, message string }

func (r refusal) Error() string { return r.message }

func asRefusal(err error, out *refusal) bool {
	r, ok := err.(refusal)
	if ok {
		*out = r
	}
	return ok
}

// refuse leaves the pool without a class and says why, on the pool's
// HelmRelease, where its operator looks: an event, and an annotation that
// outlives it. The HelmRelease status belongs to helm-controller.
func (m *Migrator) refuse(ctx context.Context, hr *helmv2.HelmRelease, reason, message string) error {
	if hr.Annotations[MigrationAnnotation] == reason+": "+message {
		return nil
	}
	m.Recorder.Eventf(hr, nil, corev1.EventTypeWarning, "MigrationRefused", "ClassifyPool", "%s: %s", reason, message)
	patch := client.MergeFrom(hr.DeepCopy())
	if hr.Annotations == nil {
		hr.Annotations = map[string]string{}
	}
	hr.Annotations[MigrationAnnotation] = reason + ": " + message
	return m.Patch(ctx, hr, patch)
}

// The lock fails a patch built on a stale read instead of removing a refusal
// written since.
func (m *Migrator) clearRefusal(ctx context.Context, hr *helmv2.HelmRelease) error {
	if _, set := hr.Annotations[MigrationAnnotation]; !set {
		return nil
	}
	patch := client.MergeFromWithOptions(hr.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(hr.Annotations, MigrationAnnotation)
	return m.Patch(ctx, hr, patch)
}

func (m *Migrator) SetupWithManager(mgr ctrl.Manager) error {
	pools := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetLabels()[appsv1alpha1.ApplicationKindLabel] == "KubernetesNodes"
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("workerclass-migration").
		For(&helmv2.HelmRelease{}, builder.WithPredicates(pools)).
		Complete(m)
}

// resolutionInputs are the keys of values LegacyClass reads: the class, the
// OS settings it moves into the class, and the other fields Resolve reads, of
// proxmox only templateTags. Other referenced settings stay referenced,
// notably _cluster and _namespace.
func resolutionInputs(values map[string]any) []string {
	fields := config.OSSettings(values)
	for _, field := range append([]string{config.ClassField}, config.ResolvedFields...) {
		if _, present := values[field]; present && field != "proxmox" && !slices.Contains(config.OSFields, field) {
			fields = append(fields, field)
		}
	}
	return fields
}

func referenceNames(hr *helmv2.HelmRelease) string {
	names := make([]string, 0, len(hr.Spec.ValuesFrom))
	for _, ref := range hr.Spec.ValuesFrom {
		names = append(names, ref.Kind+"/"+hr.Namespace+"/"+ref.Name)
	}
	return strings.Join(names, ", ")
}

func inlineClass(hr *helmv2.HelmRelease) string {
	if hr.Spec.Values == nil {
		return ""
	}
	var values struct {
		WorkerClassName string `json:"workerClassName"`
	}
	if json.Unmarshal(hr.Spec.Values.Raw, &values) != nil {
		return ""
	}
	return values.WorkerClassName
}
