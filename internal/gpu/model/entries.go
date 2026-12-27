/*
Copyright 2026 The Cozystack Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/cozystack/cozystack/internal/gpu"
)

// ClassEntry is one className entry of a gpus list: count GPUs of a class.
type ClassEntry struct {
	ClassName string `json:"className"`
	Count     int32  `json:"count"`
}

// ParseClassEntries reads a JSON list of class entries. Count defaults to 1.
// An empty list, an unknown field or an entry without a valid class name is
// an error, so a mistyped list never reads as no GPUs. Keys are read exactly,
// as the chart does: one that differs only in case is an unknown field. A
// count is read as the chart reads it, so 2, 2.0 and 2e0 agree, and the
// counts together hold at most gpu.MaxVMIUnits.
func ParseClassEntries(raw string) ([]ClassEntry, error) {
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if len(entries) == 0 {
		return nil, errors.New("no entries")
	}
	out := make([]ClassEntry, 0, len(entries))
	var total int64
	for i, e := range entries {
		for key := range e {
			if key != "className" && key != "count" {
				return nil, fmt.Errorf("entry %d: unknown field %q", i, key)
			}
		}
		var className string
		if data, ok := e["className"]; ok {
			if err := json.Unmarshal(data, &className); err != nil {
				return nil, fmt.Errorf("entry %d: className: %w", i, err)
			}
		}
		if errs := validation.IsDNS1123Label(className); len(errs) > 0 {
			return nil, fmt.Errorf("entry %d: className %q: %s", i, className, strings.Join(errs, "; "))
		}
		count := int64(1)
		if data, ok := e["count"]; ok && string(data) != "null" {
			n, err := WholeNumber(data)
			if err != nil {
				return nil, fmt.Errorf("entry %d: count: %w", i, err)
			}
			if !n.IsInt64() {
				return nil, fmt.Errorf("entry %d: count is beyond %d", i, gpu.MaxVMIUnits)
			}
			count = n.Int64()
		}
		if count < 1 {
			return nil, fmt.Errorf("entry %d: count %d is below 1", i, count)
		}
		if count > gpu.MaxVMIUnits-total {
			return nil, fmt.Errorf("entry %d: the entries hold at most %d GPU units together", i, gpu.MaxVMIUnits)
		}
		total += count
		out = append(out, ClassEntry{ClassName: className, Count: int32(count)})
	}
	return out, nil
}

// GPUResourceNames is the set of GPU resource names: the hoster's list,
// the classes' resource names and the GPU names of the KubeVirt
// permittedHostDevices table. None of them replaces another.
func GPUResourceNames(hoster []string, classes []Class, table []string) sets.Set[string] {
	out := sets.New[string]()
	for _, n := range hoster {
		out.Insert(n)
	}
	for _, c := range classes {
		out.Insert(string(c.ResourceName))
	}
	for _, n := range table {
		out.Insert(n)
	}
	out.Delete("")
	return out
}
