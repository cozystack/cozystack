package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestDependenciesDetectChangesBeforeThePoolPatch(t *testing.T) {
	for _, scenario := range []string{"content changed", "identity changed", "deleted", "optional appeared", "unchanged"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			original := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "values", Namespace: "tenant-a", UID: "original"}, Data: map[string]string{"values.yaml": "_cluster: {}"}}
			var objects []client.Object
			if scenario != "optional appeared" {
				objects = append(objects, original)
			}
			_, c := newReconciler(t, objects...)
			r := &dependencyReader{Reader: c, seen: map[string]dependency{}}
			key := client.ObjectKeyFromObject(original)
			_ = r.Get(ctx, key, &corev1.ConfigMap{})
			current := &corev1.ConfigMap{}
			_ = c.Get(ctx, key, current)
			switch scenario {
			case "content changed":
				current.Data["values.yaml"] = "gpus: []"
				if err := c.Update(ctx, current); err != nil {
					t.Fatal(err)
				}
			case "identity changed", "deleted":
				if err := c.Delete(ctx, current); err != nil {
					t.Fatal(err)
				}
				if scenario == "identity changed" {
					current.SetResourceVersion("")
					current.SetUID(types.UID("replacement"))
					if err := c.Create(ctx, current); err != nil {
						t.Fatal(err)
					}
				}
			case "optional appeared":
				if err := c.Create(ctx, original); err != nil {
					t.Fatal(err)
				}
			}
			unchanged, err := r.unchanged(ctx)
			if err != nil || unchanged != (scenario == "unchanged") {
				t.Fatalf("unchanged %v, err %v", unchanged, err)
			}
		})
	}
}
