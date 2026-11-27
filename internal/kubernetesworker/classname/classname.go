// Package classname names generated WorkerClasses after their content, so a
// changed configuration gets a new class instead of changing an immutable one.
package classname

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
)

// Hash is the first eight hex characters of the SHA-256 of the spec's
// canonical JSON: keys sorted, no whitespace, null, empty strings and empty
// objects omitted at every level. Lists are kept even when empty, since an
// empty kernelModules list differs from an absent one.
func Hash(spec workers.WorkerClassSpec) (string, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	var tree any
	if err = json.Unmarshal(raw, &tree); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(prune(tree))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])[:8], nil
}

func prune(v any) any {
	switch value := v.(type) {
	case map[string]any:
		for key, member := range value {
			member = prune(member)
			if m, ok := member.(map[string]any); member == nil || member == "" || (ok && len(m) == 0) {
				delete(value, key)
				continue
			}
			value[key] = member
		}
		return value
	case []any:
		for i := range value {
			value[i] = prune(value[i])
		}
	}
	return v
}
