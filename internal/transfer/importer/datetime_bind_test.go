package importer

import (
	"testing"
	"time"
)

// The exporter keeps sub-second digits and, for a column that stores a zone,
// the offset (see exporter.formatTimeValue). Both must round-trip into the
// bound time.Time: truncating them collapsed the rows of a TIMESTAMP-keyed
// table onto one key, and dropping the offset moved a zoned value by the
// hours of its zone.
func TestUnit_ParseDatetimeBind(t *testing.T) {
	utc := time.FixedZone("UTC", 0)
	plus8 := time.FixedZone("", 8*3600)
	for _, tc := range []struct {
		in   string
		want time.Time
	}{
		{"20240615083000", time.Date(2024, 6, 15, 8, 30, 0, 0, utc)},
		{"20240615083000.123456", time.Date(2024, 6, 15, 8, 30, 0, 123456000, utc)},
		{"20240615083000.5", time.Date(2024, 6, 15, 8, 30, 0, 500000000, utc)},
		{"20240615163000.123456+08:00", time.Date(2024, 6, 15, 16, 30, 0, 123456000, plus8)},
		{"20240615163000+08:00", time.Date(2024, 6, 15, 16, 30, 0, 0, plus8)},
		{"2024-06-15 08:30:00.123456", time.Date(2024, 6, 15, 8, 30, 0, 123456000, utc)},
		{"2024-06-15 16:30:00.123456+08:00", time.Date(2024, 6, 15, 16, 30, 0, 123456000, plus8)},
		{"2024-06-15T16:30:00.5+08:00", time.Date(2024, 6, 15, 16, 30, 0, 500000000, plus8)},
		{"9999-12-31 00:00:00", time.Date(9999, 12, 31, 0, 0, 0, 0, utc)},
	} {
		got, err := parseDatetimeBind(tc.in)
		if err != nil {
			t.Errorf("parse %q: %v", tc.in, err)
			continue
		}
		_, gotOff := got.Zone()
		_, wantOff := tc.want.Zone()
		// Wall clock, fraction and offset: not only the instant.
		if got.Format("2006-01-02 15:04:05.999999999") != tc.want.Format("2006-01-02 15:04:05.999999999") ||
			gotOff != wantOff {
			t.Errorf("parse %q = %v (offset %d), want %v (offset %d)", tc.in, got, gotOff, tc.want, wantOff)
		}
	}
	for _, bad := range []string{"20240615083000.abc", "20240615083000.", "20240615083000+8:00", "20240615083000+08:00X", "x"} {
		if _, err := parseDatetimeBind(bad); err == nil {
			t.Errorf("parse %q must fail", bad)
		}
	}
}
