// SPDX-License-Identifier: Apache-2.0

// Package restore writes the OS settings of pools on a WorkerClass back into
// the fields the chart before WorkerClass reads, before a rollback to it.
package restore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const (
	// HoldAnnotation on a pool's HelmRelease keeps the migration hook from
	// moving the pool back onto a class.
	HoldAnnotation = "workerclasses.cozystack.io/migration-hold"
	heldValue      = "restored-for-rollback"
	// RenderedByLabel is set by helm-controller on a HelmRelease another
	// HelmRelease renders; that parent would write its own values back.
	RenderedByLabel = "helm.toolkit.fluxcd.io/name"
	kindLabel       = "apps.cozystack.io/application.kind"
)

// ErrNoClass is a pool that has no class to restore from.
var ErrNoClass = errors.New("the pool has no WorkerClass")

// Renderer renders a chart for a pool's HelmRelease with values.
type Renderer func(ctx context.Context, hr *helmv2.HelmRelease, chart string, values map[string]any) ([]byte, error)

// Restorer proves and builds the restored values of one pool.
type Restorer struct {
	Client client.Reader
	// OldChart is the extracted chart before WorkerClass the rollback goes to.
	OldChart string
	Render   Renderer
}

// Restore returns the inline values that make the chart before WorkerClass
// render the templates the pool runs, read from those templates rather than
// from the class, which may have been edited since the pool was rendered.
// It fails when that chart renders other template names than the live
// MachineDeployment references, which is the case when the class-aware chart
// rendered the pool anew in a way the earlier chart cannot reproduce.
func (r *Restorer) Restore(ctx context.Context, hr *helmv2.HelmRelease) (map[string]any, error) {
	if hr.Spec.Values == nil {
		return nil, fmt.Errorf("the pool has no inline values")
	}
	var inline map[string]any
	if err := json.Unmarshal(hr.Spec.Values.Raw, &inline); err != nil {
		return nil, err
	}
	refs, err := ReferenceValues(ctx, r.Client, hr)
	if err != nil {
		return nil, err
	}
	if _, ok := refs["workerClassName"]; ok {
		return nil, fmt.Errorf("workerClassName is set through valuesFrom; restoring removes only the inline value, so remove it from the referenced object first")
	}
	if class, _ := inline["workerClassName"].(string); class == "" {
		return nil, ErrNoClass
	}
	values := MergeValues(refs, inline)
	cluster, _ := values["cluster"].(string)
	group := strings.TrimPrefix(hr.GetReleaseName(), "kubernetes-nodes-"+cluster+"-")
	// The name of kubernetes-nodes.clusterName in the pool chart, which names
	// the MachineDeployment; the two have to stay equal.
	clusterName, _ := values["clusterReleaseName"].(string)
	if clusterName == "" {
		clusterName = "kubernetes-" + cluster
	}
	md, err := r.get(ctx, schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta1", Kind: "MachineDeployment"}, hr.GetReleaseNamespace(), clusterName+"-"+group)
	if err != nil {
		return nil, err
	}
	switch kind, _, _ := unstructured.NestedString(md.Object, "spec", "template", "spec", "bootstrap", "configRef", "kind"); kind {
	case "TalosConfigTemplate":
	case "":
		return nil, fmt.Errorf("the pool's MachineDeployment names no bootstrap template")
	default:
		return nil, fmt.Errorf("the pool's workers are bootstrapped by a %s, and the chart before WorkerClass renders Talos workers only: remove the pool before the rollback", kind)
	}
	running := templateNames(md)
	live := Live{}
	if live.Bootstrap, err = r.get(ctx, schema.GroupVersionKind{Group: "bootstrap.cluster.x-k8s.io", Version: "v1alpha3", Kind: "TalosConfigTemplate"}, md.GetNamespace(), running[0]); err != nil {
		return nil, err
	}
	kind, _, _ := unstructured.NestedString(md.Object, "spec", "template", "spec", "infrastructureRef", "kind")
	if live.MachineTemplate, err = r.get(ctx, schema.GroupVersionKind{Group: "infrastructure.cluster.x-k8s.io", Version: "v1alpha1", Kind: kind}, md.GetNamespace(), running[1]); err != nil {
		return nil, err
	}
	volumes, _, _ := unstructured.NestedSlice(live.MachineTemplate.Object, "spec", "template", "spec", "virtualMachineTemplate", "spec", "dataVolumeTemplates")
	for _, volume := range volumes {
		volume, _ := volume.(map[string]any)
		if name, ok, _ := unstructured.NestedString(volume, "spec", "source", "http", "certConfigMap"); ok && name != "" {
			ca := &corev1.ConfigMap{}
			if err = r.Client.Get(ctx, types.NamespacedName{Namespace: md.GetNamespace(), Name: name}, ca); err != nil {
				return nil, fmt.Errorf("reading the factory CA %s: %w", name, err)
			}
			live.FactoryCA = ca.Data["ca.pem"]
		}
	}
	factoryURL, err := oldFactoryURL(r.OldChart)
	if err != nil {
		return nil, err
	}
	settings, err := FromLive(live, factoryURL)
	if err != nil {
		return nil, err
	}
	// The earlier chart loads NVIDIA modules on a GPU pool by itself; the
	// list is written back only when that rule gives the pool another one.
	var rendered [2]string
	for _, modules := range []bool{false, true} {
		restored := Values(inline, settings, modules)
		out, err := r.Render(ctx, hr, r.OldChart, MergeValues(refs, restored))
		if err != nil {
			return nil, err
		}
		deployment, err := renderedDeployment(out)
		if err != nil {
			return nil, err
		}
		if rendered = templateNames(deployment); rendered == running {
			return restored, nil
		}
	}
	return nil, fmt.Errorf("the chart before WorkerClass renders the templates %s and %s, and the pool runs %s and %s; it was rendered anew in a way that chart cannot reproduce", rendered[0], rendered[1], running[0], running[1])
}

func (r *Restorer) get(ctx context.Context, gvk schema.GroupVersionKind, namespace, name string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj); err != nil {
		return nil, fmt.Errorf("reading %s %s/%s: %w", gvk.Kind, namespace, name, err)
	}
	return obj, nil
}

func templateNames(md *unstructured.Unstructured) [2]string {
	bootstrap, _, _ := unstructured.NestedString(md.Object, "spec", "template", "spec", "bootstrap", "configRef", "name")
	machine, _, _ := unstructured.NestedString(md.Object, "spec", "template", "spec", "infrastructureRef", "name")
	return [2]string{bootstrap, machine}
}

func renderedDeployment(raw []byte) (*unstructured.Unstructured, error) {
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("the chart rendered no MachineDeployment")
		} else if err != nil {
			return nil, err
		}
		if obj.GetKind() == "MachineDeployment" {
			return obj, nil
		}
	}
}

// oldFactoryURL is the factory the earlier chart defaults to, which a pool
// that imports nothing over HTTP stores as it did before.
func oldFactoryURL(chart string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(chart, "values.yaml"))
	if err != nil {
		return "", err
	}
	var values struct {
		Talos struct {
			ImageFactoryURL string `json:"imageFactoryURL"`
		} `json:"talos"`
	}
	if err = yaml.Unmarshal(raw, &values); err != nil {
		return "", err
	}
	return values.Talos.ImageFactoryURL, nil
}

// Write stores the restored values and the migration hold in one write
// conditional on the resourceVersion the pool was read at.
func Write(ctx context.Context, c client.Client, hr *helmv2.HelmRelease, values map[string]any) error {
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	patch := client.MergeFromWithOptions(hr.DeepCopy(), client.MergeFromWithOptimisticLock{})
	hr.Spec.Values = &ext.JSON{Raw: raw}
	if hr.Annotations == nil {
		hr.Annotations = map[string]string{}
	}
	hr.Annotations[HoldAnnotation] = heldValue
	return c.Patch(ctx, hr, patch)
}

// All restores every pool HelmRelease the application API wrote, reports
// each pool it leaves and why, and fails after the last pool if one failed or
// a report could not be written; it undoes no pool it wrote.
func All(ctx context.Context, c client.Reader, restore func(context.Context, *helmv2.HelmRelease) (string, error), out io.Writer) error {
	list := &helmv2.HelmReleaseList{}
	if err := c.List(ctx, list, client.MatchingLabels{kindLabel: "KubernetesNodes"}); err != nil {
		return err
	}
	sort.Slice(list.Items, func(i, j int) bool {
		a, b := list.Items[i], list.Items[j]
		return a.Namespace < b.Namespace || a.Namespace == b.Namespace && a.Name < b.Name
	})
	failed := 0
	var writeErr error
	report := func(format string, args ...any) {
		if _, err := fmt.Fprintf(out, format, args...); err != nil && writeErr == nil {
			writeErr = err
		}
	}
	for i := range list.Items {
		hr := &list.Items[i]
		id := hr.Namespace + "/" + hr.Name
		if parent, ok := hr.Labels[RenderedByLabel]; ok {
			report("%s: skipped: rendered by HelmRelease %s\n", id, parent)
			continue
		}
		if hold, ok := hr.Annotations[HoldAnnotation]; ok {
			report("%s: skipped: %s is %q\n", id, HoldAnnotation, hold)
			continue
		}
		result, err := restore(ctx, hr)
		switch {
		case errors.Is(err, ErrNoClass):
			report("%s: skipped: %v\n", id, err)
		case err != nil:
			failed++
			report("%s: failed: %v\n", id, err)
		default:
			report("%s: %s\n", id, result)
		}
	}
	var failures error
	if failed > 0 {
		failures = fmt.Errorf("%d of %d pools failed", failed, len(list.Items))
	}
	return errors.Join(failures, writeErr)
}
