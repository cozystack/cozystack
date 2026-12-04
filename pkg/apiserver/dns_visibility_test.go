// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Cozystack Authors.

package apiserver

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func migrationClientWithListError(err error) client.WithWatch {
	return fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return err
		},
	}).Build()
}

func TestRunDNSVisibilityMigrationAllowsMissingCiliumCRD(t *testing.T) {
	tests := map[string]error{
		"REST mapping is absent": &meta.NoKindMatchError{
			GroupKind:        schema.GroupKind{Group: "cilium.io", Kind: "CiliumNetworkPolicy"},
			SearchedVersions: []string{"v2"},
		},
		"CRD endpoint is absent": apierrors.NewNotFound(
			schema.GroupResource{Group: "cilium.io", Resource: "ciliumnetworkpolicies"}, ""),
	}
	for name, listErr := range tests {
		t.Run(name, func(t *testing.T) {
			if err := runDNSVisibilityMigration(context.Background(), migrationClientWithListError(listErr)); err != nil {
				t.Fatalf("missing Cilium backend must not block API startup: %v", err)
			}
		})
	}
}

func TestRunDNSVisibilityMigrationPropagatesBackendErrors(t *testing.T) {
	listErr := errors.New("discovery unavailable")
	err := runDNSVisibilityMigration(context.Background(), migrationClientWithListError(listErr))
	if !errors.Is(err, listErr) {
		t.Fatalf("runDNSVisibilityMigration error = %v, want wrapped %v", err, listErr)
	}
}
