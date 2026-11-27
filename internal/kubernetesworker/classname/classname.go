// Package classname names generated WorkerClasses after their content, so a
// changed configuration gets a new class instead of changing an immutable one.
package classname

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
)

// Hash is the first forty hex characters of the SHA-256 of the spec's
// canonical JSON: keys sorted, no whitespace, with only omissions declared
// by the type's JSON tags. Empty dictionary values and source discriminators
// remain part of the spec, even when the same render has another encoding.
func Hash(spec workers.WorkerClassSpec) (string, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	var tree any
	if err = json.Unmarshal(raw, &tree); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(tree)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])[:40], nil
}
