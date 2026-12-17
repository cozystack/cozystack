package backupcontroller

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

// newReconcilerScheme serves the core types, Events included, and the
// backups.cozystack.io API, all a Plan reconciler reads or writes.
func newReconcilerScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add clientgoscheme: %v", err)
	}
	if err := backupsv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add backupsv1alpha1: %v", err)
	}
	return s
}
