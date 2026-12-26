package data

import (
	"errors"
	"math"
	"testing"
)

func TestProjectedSize(t *testing.T) {
	cases := []struct {
		name     string
		used     int64
		existing int64
		incoming int64
		want     int64
	}{
		{"new file", 900_000_000, 0, 200_000_000, 1_100_000_000},
		{"overwrite shrink", 900_000_000, 100_000_000, 50_000_000, 850_000_000},
		{"overwrite grow", 900_000_000, 100_000_000, 200_000_000, 1_000_000_000},
		{"overwrite same", 900_000_000, 100_000_000, 100_000_000, 900_000_000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ProjectedSize(c.used, c.existing, c.incoming); got != c.want {
				t.Errorf("got %d, want %d", got, c.want)
			}
		})
	}
}

func TestQuotaCheck(t *testing.T) {
	quota := int64(1024 * 1024 * 1024) // 1 GiB
	if err := QuotaCheck(900_000_000, 0, 200_000_000, quota); err == nil {
		t.Error("want quota exceeded")
	}
	if err := QuotaCheck(900_000_000, 100_000_000, 50_000_000, quota); err != nil {
		t.Errorf("want OK, got %v", err)
	}
	if err := QuotaCheck(900_000_000, 100_000_000, 200_000_000, quota); err != nil {
		t.Errorf("want OK at exact cap, got %v", err)
	}
	// Usage above the quota, as after the quota was lowered.
	for _, tc := range []struct {
		name               string
		existing, incoming int64
		want               bool
	}{
		{"new empty file", 0, 0, true},
		{"emptied file", 100, 0, true},
		{"smaller file", 100, 99, true},
		{"same size", 100, 100, true},
		{"one byte more", 100, 101, false},
		{"new file", 0, 1, false},
	} {
		if err := QuotaCheck(quota+1000, tc.existing, tc.incoming, quota); (err == nil) != tc.want {
			t.Errorf("over quota, %s: %v, want accepted = %v", tc.name, err, tc.want)
		}
	}
	if err := QuotaCheck(quota, 0, 0, quota); err != nil {
		t.Errorf("an empty file fits a full quota, got %v", err)
	}
	if err := QuotaCheck(900_000_000, 0, 200_000_000, 0); err != nil {
		t.Errorf("quota=0 means unlimited, got %v", err)
	}
}

func TestQuotaCheck_OverflowingProjection(t *testing.T) {
	for _, quota := range []int64{1 << 20, math.MaxInt64} {
		var qe *QuotaError
		if err := QuotaCheck(1, 0, math.MaxInt64, quota); !errors.As(err, &qe) {
			t.Fatalf("quota %d: overflowing projection must be rejected, got %v", quota, err)
		}
		if qe.WouldBeBytes < 0 {
			t.Fatalf("overflow reported negative usage: %+v", qe)
		}
	}
	if got := ProjectedSize(1, 0, math.MaxInt64); got != math.MaxInt64 {
		t.Fatalf("unrepresentable projection = %d, want saturated maximum", got)
	}
	if err := QuotaCheck(1, 0, math.MaxInt64-1, math.MaxInt64); err != nil {
		t.Fatalf("exact representable cap must still fit: %v", err)
	}
	if err := QuotaCheck(1, 1, math.MaxInt64, math.MaxInt64); err != nil {
		t.Fatalf("replacement frees the existing byte: %v", err)
	}
	if err := QuotaCheck(1, 0, math.MaxInt64, 0); err != nil {
		t.Fatalf("disabled quota must remain unlimited: %v", err)
	}
}
