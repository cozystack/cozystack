package quota

import "k8s.io/apimachinery/pkg/api/resource"

// Decision is a quota verdict, separate from an unavailable computation.
type Decision uint8

const (
	Undecided Decision = iota
	Allowed
	QuotaDenied
)

// InvalidIncoming identifies malformed prospective input, not numerical debt.
type InvalidIncoming struct{ Cause error }

func (e *InvalidIncoming) Error() string { return "invalid incoming quota input: " + e.Cause.Error() }
func (e *InvalidIncoming) Unwrap() error { return e.Cause }

// UnavailableState means the operation's required stored input is not known.
type UnavailableState struct{ Cause error }

func (e *UnavailableState) Error() string { return "quota state unavailable: " + e.Cause.Error() }
func (e *UnavailableState) Unwrap() error { return e.Cause }

// UnsupportedDebtTransition identifies an operation outside the limited debt policy.
type UnsupportedDebtTransition struct{ Shape string }

func (e *UnsupportedDebtTransition) Error() string { return "unsupported debt transition: " + e.Shape }

func maximumQuantity(a, b resource.Quantity) resource.Quantity {
	if a.Cmp(b) < 0 {
		return b.DeepCopy()
	}
	return a.DeepCopy()
}

func sameQuantity(a, b *resource.Quantity) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Cmp(*b) == 0
}

// Headroom keeps exact finite budget separate from a genuinely unbounded result.
// Computation failure is returned as an error, never as a zero Headroom.
type Headroom struct {
	Exact     resource.Quantity
	Unlimited bool
}
