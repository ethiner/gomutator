// Package sample is a target package for checking how gomutator works.
//
// Its tests deliberately leave gaps at boundary values. See README.md for the expected results.
package sample

// Clamp limits x to the range [lo, hi].
func Clamp(x, lo, hi int) int {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}

// IsAdult reports whether age is 18 or over.
func IsAdult(age int) bool {
	return age >= 18
}

// Discount returns the total with 10% off if it is 10000 yen or more.
func Discount(total int) int {
	if total >= 10000 {
		return total - total/10
	}
	return total
}
