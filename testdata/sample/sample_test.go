package sample

import "testing"

func TestClamp(t *testing.T) {
	tests := []struct{ x, want int }{
		{-5, 0},
		{5, 5},
		{15, 10},
	}
	for _, tt := range tests {
		if got := Clamp(tt.x, 0, 10); got != tt.want {
			t.Errorf("Clamp(%d, 0, 10) = %d, want %d", tt.x, got, tt.want)
		}
	}
}

// Exactly 18 is not tested, so the mutant that changes >= to > should survive.
func TestIsAdult(t *testing.T) {
	if !IsAdult(20) {
		t.Error("IsAdult(20) = false, want true")
	}
	if IsAdult(10) {
		t.Error("IsAdult(10) = true, want false")
	}
}

// The boundary of 10000 yen is tested, so the mutant that changes >= to > should be detected.
func TestDiscount(t *testing.T) {
	tests := []struct{ total, want int }{
		{9999, 9999},
		{10000, 9000},
		{20000, 18000},
	}
	for _, tt := range tests {
		if got := Discount(tt.total); got != tt.want {
			t.Errorf("Discount(%d) = %d, want %d", tt.total, got, tt.want)
		}
	}
}
