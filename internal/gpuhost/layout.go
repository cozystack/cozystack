// SPDX-License-Identifier: Apache-2.0

package gpuhost

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

// Layout names, per node selector, the vGPU profile of each GPU model whose
// GPUs on the node are split into VFs. Whether a GPU is split at all is host
// configuration; the layout cannot make a GPU whole or split.
type Layout struct {
	Nodes []NodeProfiles `json:"nodes"`
}

// NodeProfiles maps "<vendor>:<device>" in lowercase hex to a profile in the
// form the device plugin advertises it, such as NVIDIA_L40S-24C.
type NodeProfiles struct {
	Selector metav1.LabelSelector `json:"selector"`
	Profiles map[string]string    `json:"profiles"`
}

var modelKey = regexp.MustCompile(`^([0-9a-f]{4}):([0-9a-f]{4})$`)

// ParseLayout reads and validates a layout.
func ParseLayout(data []byte) (*Layout, error) {
	l := &Layout{}
	if err := yaml.UnmarshalStrict(data, l); err != nil {
		return nil, err
	}
	if err := l.Validate(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *Layout) Validate() error {
	var errs []error
	for i, n := range l.Nodes {
		if _, err := metav1.LabelSelectorAsSelector(&n.Selector); err != nil {
			errs = append(errs, fmt.Errorf("nodes[%d].selector: %w", i, err))
		}
		keys := make([]string, 0, len(n.Selector.MatchLabels)+len(n.Selector.MatchExpressions))
		for k := range n.Selector.MatchLabels {
			keys = append(keys, k)
		}
		for _, e := range n.Selector.MatchExpressions {
			keys = append(keys, e.Key)
		}
		for _, k := range keys {
			if IsLabelerOwned(k) {
				errs = append(errs, fmt.Errorf("nodes[%d].selector: %q is a label the layout writes itself and cannot select on", i, k))
			}
		}
		for model, profile := range n.Profiles {
			if !modelKey.MatchString(model) {
				errs = append(errs, fmt.Errorf("nodes[%d].profiles: %q is not <vendor>:<device> in lowercase hex", i, model))
			}
			if profile == Passthrough {
				errs = append(errs, fmt.Errorf("nodes[%d].profiles[%s]: %q is not a profile; leave the model out instead", i, model, profile))
			}
			if msgs := validation.IsValidLabelValue(profile); len(msgs) > 0 || profile == "" {
				errs = append(errs, fmt.Errorf("nodes[%d].profiles[%s]: %q is not a label value: %s", i, model, profile, strings.Join(msgs, "; ")))
			}
		}
	}
	return errors.Join(errs...)
}

// DesiredLabels returns the workload label and one label for every model the
// layout names, for a node with the given labels. The first selector that
// covers the node gives its profiles; every other model is passthrough.
func (l *Layout) DesiredLabels(nodeLabels map[string]string) (map[string]string, error) {
	var profiles map[string]string
	for i := range l.Nodes {
		sel, err := metav1.LabelSelectorAsSelector(&l.Nodes[i].Selector)
		if err != nil {
			return nil, err
		}
		if sel.Matches(labels.Set(nodeLabels)) {
			profiles = l.Nodes[i].Profiles
			break
		}
	}
	out := map[string]string{WorkloadLabel: WorkloadPassthrough}
	if len(profiles) > 0 {
		out[WorkloadLabel] = WorkloadVGPU
	}
	for _, model := range l.models() {
		m := modelKey.FindStringSubmatch(model)
		value := Passthrough
		if p, ok := profiles[model]; ok {
			value = p
		}
		out[ModelLabel(m[1], m[2])] = value
	}
	return out, nil
}

func (l *Layout) models() []string {
	seen := map[string]bool{}
	for _, n := range l.Nodes {
		for model := range n.Profiles {
			seen[model] = true
		}
	}
	out := make([]string, 0, len(seen))
	for model := range seen {
		out = append(out, model)
	}
	sort.Strings(out)
	return out
}
