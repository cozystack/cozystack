// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/rabbitmqtypes"
)

const (
	rabbitmqStateKey   = "state.json"
	rabbitmqStateLabel = "backups.cozystack.io/rabbitmq-restorejob-uid"
)

// rabbitmqRestoreState is all that finishing or undoing an exchange of volumes
// needs. It does not refer to the Backup, which may be deleted meanwhile.
//
// It is a Secret in the controller's own namespace: it holds password hashes,
// and the driver acts on the names in it with rights over the whole cluster,
// so it must not come from an object that users of the application can edit.
type rabbitmqRestoreState struct {
	RestoreJob string               `json:"restoreJob"`
	Namespace  string               `json:"namespace"`
	Cluster    string               `json:"cluster"`
	ClusterUID types.UID            `json:"clusterUID"`
	Marker     string               `json:"marker"`
	Step       string               `json:"step"`
	Since      metav1.Time          `json:"since"`
	Failure    string               `json:"failure,omitempty"`
	Volumes    []rabbitmqVolumeSwap `json:"volumes"`
	// Users is set once the users of the running brokers are read.
	Users *rabbitmqAccess `json:"users,omitempty"`

	resourceVersion string
	// owner is the UID of RestoreJob.
	owner types.UID
}

// rabbitmqStateKeyOf names the state after the cluster, so a cluster has one at
// most. A namespace has no dots in its name.
func (r *RestoreJobReconciler) rabbitmqStateKeyOf(namespace, cluster string) types.NamespacedName {
	return types.NamespacedName{Namespace: r.StateNamespace, Name: "rabbitmq-restore." + namespace + "." + cluster}
}

func parseRabbitmqRestoreState(secret *corev1.Secret) (*rabbitmqRestoreState, error) {
	st := &rabbitmqRestoreState{resourceVersion: secret.ResourceVersion, owner: types.UID(secret.Labels[rabbitmqStateLabel])}
	if err := json.Unmarshal(secret.Data[rabbitmqStateKey], st); err != nil {
		return nil, fmt.Errorf("read Secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return st, nil
}

// storedRabbitmqRestore returns the restore the cluster is in, if any. It may
// be one that failed and only goes on once its RestoreJob is deleted.
func (r *RestoreJobReconciler) storedRabbitmqRestore(ctx context.Context, namespace, cluster string) (*rabbitmqRestoreState, error) {
	secret := &corev1.Secret{}
	if err := r.apiReader().Get(ctx, r.rabbitmqStateKeyOf(namespace, cluster), secret); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return parseRabbitmqRestoreState(secret)
}

// rabbitmqRestoreState returns nil for a RestoreJob that has not touched the
// brokers, or has nothing left to do to them. It is found by the RestoreJob
// alone: the application's name comes from the Backup, which may be gone.
func (r *RestoreJobReconciler) rabbitmqRestoreState(ctx context.Context, rj *backupsv1alpha1.RestoreJob) (*rabbitmqRestoreState, error) {
	if r.StateNamespace == "" {
		return nil, nil
	}
	secrets := &corev1.SecretList{}
	if err := r.apiReader().List(ctx, secrets, client.InNamespace(r.StateNamespace), client.MatchingLabels{rabbitmqStateLabel: string(rj.UID)}); err != nil || len(secrets.Items) == 0 {
		return nil, err
	}
	return parseRabbitmqRestoreState(&secrets.Items[0])
}

// saveRabbitmqRestoreState fails if the stored state is not the one st was read
// from.
func (r *RestoreJobReconciler) saveRabbitmqRestoreState(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	key := r.rabbitmqStateKeyOf(st.Namespace, st.Cluster)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Labels: map[string]string{rabbitmqStateLabel: string(rj.UID)}},
		Data:       map[string][]byte{rabbitmqStateKey: raw},
	}
	if st.resourceVersion == "" {
		err = r.Create(ctx, secret)
	} else {
		secret.ResourceVersion = st.resourceVersion
		err = r.Update(ctx, secret)
	}
	if err != nil {
		return fmt.Errorf("save Secret %s: %w", key, err)
	}
	st.resourceVersion = secret.ResourceVersion
	return nil
}

func (r *RestoreJobReconciler) dropRabbitmqRestoreState(ctx context.Context, st *rabbitmqRestoreState) error {
	key := r.rabbitmqStateKeyOf(st.Namespace, st.Cluster)
	return client.IgnoreNotFound(r.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}))
}

// ownRabbitmqVolume refuses a volume that does not belong to the claim it is
// expected to: the driver may write to every volume of the cluster.
func ownRabbitmqVolume(pv *corev1.PersistentVolume, namespace string, swap rabbitmqVolumeSwap) error {
	ref := pv.Spec.ClaimRef
	if ref == nil || ref.Namespace != namespace || ref.Name != swap.Claim && ref.Name != swap.Filled {
		return fmt.Errorf("PersistentVolume %s does not belong to claim %s/%s", pv.Name, namespace, swap.Claim)
	}
	return nil
}

// rabbitmqClusterGone reports whether the cluster the restore began with is
// deleted or about to be. One made anew under its name is another cluster.
func (r *RestoreJobReconciler) rabbitmqClusterGone(ctx context.Context, namespace string, st *rabbitmqRestoreState) (bool, error) {
	cluster := &rabbitmqtypes.RabbitmqCluster{}
	err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: st.Cluster}, cluster)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return err == nil && (cluster.DeletionTimestamp != nil || cluster.UID != st.ClusterUID), err
}
