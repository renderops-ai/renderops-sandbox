package platform

import (
	"testing"
	"time"
)

func TestBillingStart(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	created := now.Add(-2 * time.Hour)
	column := now.Add(-time.Hour)
	ptr := func(v time.Time) *time.Time { return &v }
	str := func(v string) *string { return &v }

	cases := []struct {
		name         string
		billedUntil  *time.Time
		legacy       *string
		want         time.Time
		wantRejected bool
	}{
		{name: "never billed", want: created},
		{name: "column", billedUntil: ptr(column), want: column},
		{name: "column before created", billedUntil: ptr(created.Add(-time.Minute)), want: created},
		{name: "newer legacy wins during switch", billedUntil: ptr(column),
			legacy: str(now.Add(-30 * time.Minute).Format(time.RFC3339Nano)), want: now.Add(-30 * time.Minute)},
		{name: "older legacy ignored", billedUntil: ptr(column),
			legacy: str(now.Add(-90 * time.Minute).Format(time.RFC3339Nano)), want: column},
		{name: "empty legacy", legacy: str(""), want: created},
		{name: "future legacy rejected", legacy: str("9999-01-01T00:00:00Z"), want: created, wantRejected: true},
		{name: "malformed legacy rejected", billedUntil: ptr(column), legacy: str("x"), want: column, wantRejected: true},
		{name: "legacy within skew", legacy: str(now.Add(time.Minute).Format(time.RFC3339Nano)), want: now.Add(time.Minute)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, rejected := billingStart(created, tc.billedUntil, tc.legacy, now)
			if !got.Equal(tc.want) || rejected != tc.wantRejected {
				t.Fatalf("billingStart = (%s, %v), want (%s, %v)", got, rejected, tc.want, tc.wantRejected)
			}
		})
	}
}
