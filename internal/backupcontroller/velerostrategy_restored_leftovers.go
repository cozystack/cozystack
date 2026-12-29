package backupcontroller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	"github.com/vmware-tanzu/velero/pkg/label"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

// maxRestoredLeftovers caps how many objects a failure message names.
const maxRestoredLeftovers = 10

// defaultRestoredResources are looked at when the Velero Restore names no
// includedResources: what the default VM strategies restore outside Helm.
var defaultRestoredResources = []string{
	"virtualmachines.kubevirt.io",
	"portclaims.sdn.cozystack.io",
	"persistentvolumeclaims",
	"pods",
	"configmaps",
	"secrets",
}

// restoredLeftovers names, as "; Velero restored ... outside Helm", the
// objects a Velero Restore created or updated in ns that no Helm release
// manages, for the failure message of a restore that failed after Velero ran.
// Nothing is deleted: they may be all that is left of the application.
//
// Velero labels every object it restores with velero.io/restore-name; the
// resources looked at are those the Restore included. HelmReleases are Flux's
// and left out, and so is an object whose release took this restore's upgrade
// and is Ready, since Helm manages it again. A resource the cluster does not
// serve is skipped. Secrets, which this controller has no right to list, and a
// resource that could not be listed are named as not checked, with the command
// that lists them.
func (r *RestoreJobReconciler) restoredLeftovers(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, veleroRestore *velerov1.Restore, ns string) string {
	if veleroRestore == nil {
		return ""
	}
	selector := velerov1.RestoreNameLabel + "=" + label.GetValidName(veleroRestore.Name)
	token := string(restoreJob.UID)
	managed := map[string]bool{}
	releaseManaged := func(name string) bool {
		if v, ok := managed[name]; ok {
			return v
		}
		hr, err := r.Resource(helmReleaseGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		ready := false
		if err == nil {
			ready, _, _ = helmReleaseOutcome(hr, token)
		}
		managed[name] = ready
		return ready
	}

	resources := veleroRestore.Spec.IncludedResources
	if len(resources) == 0 || (len(resources) == 1 && resources[0] == "*") {
		resources = defaultRestoredResources
	}
	var names, unchecked, uncheckedResources []string
	notChecked := func(res, why string) {
		unchecked = append(unchecked, fmt.Sprintf("%s (%s)", res, why))
		uncheckedResources = append(uncheckedResources, res)
	}
	// The reason alone: the text of a refusal names the controller's account.
	listFailed := func(res string, err error) {
		if isAPIAbsent(err) {
			return
		}
		getLogger(ctx).Error(err, "failed to look for restored objects", "resource", res)
		why := string(errors.ReasonForError(err))
		if why == "" {
			why = "list failed"
		}
		notChecked(res, why)
	}
	for _, res := range resources {
		gr := schema.ParseGroupResource(res)
		if gr == helmReleaseGVR.GroupResource() {
			continue
		}
		if gr == (schema.GroupResource{Resource: "secrets"}) {
			notChecked(res, "never read here")
			continue
		}
		if r.RESTMapper == nil {
			break
		}
		gvr, err := r.RESTMapper.ResourceFor(gr.WithVersion(""))
		if err != nil {
			listFailed(res, err)
			continue
		}
		list, err := r.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			listFailed(res, err)
			continue
		}
		for _, obj := range list.Items {
			if release := obj.GetAnnotations()[helmReleaseNameAnnotation]; release != "" && releaseManaged(release) {
				continue
			}
			names = append(names, fmt.Sprintf("%s/%s/%s", ns, obj.GetKind(), obj.GetName()))
		}
	}
	notes := ""
	if len(unchecked) > 0 {
		notes = fmt.Sprintf("; not checked for restored objects: %s, list them with: kubectl get %s -n %s -l %s",
			strings.Join(unchecked, ", "), strings.Join(uncheckedResources, ","), ns, selector)
	}
	if len(names) == 0 {
		return notes
	}
	sort.Strings(names)
	shown := names
	more := ""
	if len(names) > maxRestoredLeftovers {
		shown = names[:maxRestoredLeftovers]
		more = fmt.Sprintf(" and %d more", len(names)-maxRestoredLeftovers)
	}
	return fmt.Sprintf("; Velero restored %s%s outside Helm, left in place", strings.Join(shown, ", "), more) + notes
}
