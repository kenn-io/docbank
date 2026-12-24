package vaultrecord

import (
	"cmp"
	"slices"
)

// UniqueSorted returns the distinct values in ascending order.
func UniqueSorted[T cmp.Ordered](values []T) []T {
	return slices.Compact(slices.Sorted(slices.Values(values)))
}
