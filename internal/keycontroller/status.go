// SPDX-License-Identifier: Apache-2.0

package keycontroller

import (
	"context"
	"reflect"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	encryptionv1alpha1 "github.com/cozystack/cozystack/api/encryption/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

// writeStatus brings VolumeEncryptionKey default of namespace in line with what
// the pass found, creating it when it is missing, so a deleted one is rebuilt.
func (r *Reconciler) writeStatus(ctx context.Context, ns string, vk *encryptionv1alpha1.VolumeEncryptionKey,
	status encryptionv1alpha1.VolumeEncryptionKeyStatus, out outcome) error {
	if vk == nil {
		vk = &encryptionv1alpha1.VolumeEncryptionKey{ObjectMeta: metav1.ObjectMeta{
			Name:      encryptionkey.Name,
			Namespace: ns,
			// A restore must not bring back a stale status.
			Labels: map[string]string{encryptionkey.VeleroExcludeLabel: "true"},
		}}
		// AlreadyExists means the cache lags; the retry reads it.
		if err := r.Client.Create(ctx, vk); err != nil {
			return err
		}
	}
	status.Conditions = vk.Status.Conditions
	cond := metav1.Condition{
		Type:    encryptionkey.ConditionType,
		Status:  metav1.ConditionFalse,
		Reason:  string(out.reason),
		Message: out.message,
	}
	if out.reason.Ready() {
		cond.Status = metav1.ConditionTrue
	}
	status.Conditions = append([]metav1.Condition(nil), status.Conditions...)
	meta.SetStatusCondition(&status.Conditions, cond)
	if reflect.DeepEqual(status, vk.Status) {
		return nil
	}
	vk.Status = status
	return r.Client.Status().Update(ctx, vk)
}
