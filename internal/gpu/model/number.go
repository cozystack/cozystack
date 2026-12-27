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
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

const (
	// MaxNumberLen is the longest number literal a count or a replica number
	// is read from. It holds every float64 the API server admits; a longer
	// literal carries no larger value.
	MaxNumberLen = 320
	// MaxNumberExponent is the largest decimal exponent such a literal may
	// carry, in either direction.
	MaxNumberExponent = 400
)

// LiteralError is a number literal outside what is read at all, as opposed
// to a number that is read and is not whole.
type LiteralError struct{ msg string }

func (e *LiteralError) Error() string { return e.msg }

// WholeNumber reads a JSON number that is a whole number, as the chart reads
// it from the values: 2, 2.0 and 2e0 are the same. A literal longer than
// MaxNumberLen or with an exponent beyond MaxNumberExponent is a
// *LiteralError.
func WholeNumber(raw []byte) (*big.Int, error) {
	if len(raw) > MaxNumberLen {
		return nil, &LiteralError{fmt.Sprintf("a number is read from at most %d characters", MaxNumberLen)}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	number, ok := value.(json.Number)
	if !ok {
		return nil, fmt.Errorf("not a number")
	}
	text := string(number)
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		if exp, err := strconv.Atoi(text[i+1:]); err != nil || exp > MaxNumberExponent || exp < -MaxNumberExponent {
			return nil, &LiteralError{fmt.Sprintf("a number is read with an exponent of at most %d", MaxNumberExponent)}
		}
	}
	r, ok := new(big.Rat).SetString(text)
	if !ok || !r.IsInt() {
		return nil, fmt.Errorf("not a whole number")
	}
	return new(big.Int).Set(r.Num()), nil
}
