package mink

import (
	"cmp"
	"math"
	"math/big"
	"reflect"
)

// compareNumbers keeps both integer widths intact. Mixed integer/float
// comparisons use the exact represented values, including at the limits of
// the signed and unsigned 64-bit ranges.
func compareNumbers(a, b reflect.Value) (int, bool) {
	switch {
	case a.CanInt() && b.CanInt():
		return cmp.Compare(a.Int(), b.Int()), true
	case a.CanUint() && b.CanUint():
		return cmp.Compare(a.Uint(), b.Uint()), true
	case a.CanInt() && b.CanUint():
		return compareSignedUnsigned(a.Int(), b.Uint()), true
	case a.CanUint() && b.CanInt():
		return -compareSignedUnsigned(b.Int(), a.Uint()), true
	case a.CanFloat() && b.CanFloat():
		// PostgreSQL orders NaN above non-NaN and treats two NaNs as equal.
		if math.IsNaN(a.Float()) || math.IsNaN(b.Float()) {
			return -cmp.Compare(a.Float(), b.Float()), true
		}
		return cmp.Compare(a.Float(), b.Float()), true
	case a.CanFloat() && (b.CanInt() || b.CanUint()):
		return compareFloatInteger(a.Float(), b), true
	case b.CanFloat() && (a.CanInt() || a.CanUint()):
		return -compareFloatInteger(b.Float(), a), true
	}
	return 0, false
}

func compareSignedUnsigned(a int64, b uint64) int {
	if a < 0 {
		return -1
	}
	return cmp.Compare(uint64(a), b)
}

func compareFloatInteger(f float64, integer reflect.Value) int {
	if math.IsNaN(f) {
		return 1
	}
	var x, y big.Float
	x.SetFloat64(f)
	if integer.CanInt() {
		y.SetInt64(integer.Int())
	} else {
		y.SetUint64(integer.Uint())
	}
	return x.Cmp(&y)
}
