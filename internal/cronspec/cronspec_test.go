package cronspec

import (
	"testing"
	"time"
)

func TestValidateAcceptsOnlyFiveFieldExpressions(t *testing.T) {
	for _, ok := range []string{
		"0 3 * * *",
		"*/15 * * * *",
		"0 0 1 1 0",
		"30 2 * * 1-5",
		"0 3 * * 7",
		"0 3 * * 07",
		"0 3 * * 1,7",
		"0 3 * * 5-7",
		"0 3 * * 6-7",
		"0 3 * * 0-7",
		"0 3 * * 7-7",
		"0 3 * * mon-7",
		"0 3 * * */2",
		"0 3 * * */7",
		"0 3 * * 1-7/2",
		"0 3 * * 2-7/2",
		"0 3 * * 7/2",
		"TZ=UTC 0 3 * * 7",
	} {
		if err := Validate(ok); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", ok, err)
		}
		if !Valid(ok) {
			t.Errorf("Valid(%q) = false", ok)
		}
		if _, err := Parse(ok); err != nil {
			t.Errorf("Parse(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{
		"", "* * * *", "0 0 * * * *", "@daily", "@every 1h", "61 * * * *", "nope",
		"0 3 * * 8", "0 3 * * 17", "0 3 * * 70", "0 3 * * 5-8", "0 3 * * 1-17",
		"0 3 * * 7-5", "0 3 * * 7-0", "0 3 * * 1-7/0", "0 3 * * 7/0",
		"0 3 * * -7", "0 3 * * +7", "TZ=UTC",
	} {
		if Validate(bad) == nil || Valid(bad) {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func TestSundaySevenSchedulesIdenticallyToZero(t *testing.T) {
	// Saturday 2026-12-05 12:00 UTC -> Sunday is 2026-12-06.
	sat := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		expr     string
		equiv    string
		wantNext time.Time
	}{
		{"0 3 * * 7", "0 3 * * 0", time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)},
		{"0 3 * * 1,7", "0 3 * * 1,0", time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)},
		{"0 3 * * 5-7", "0 3 * * 5-6,0", time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)},
		{"0 3 * * 1-7/2", "0 3 * * 1,3,5,0", time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)},
		{"0 3 * * 2-7/2", "0 3 * * 2,4,6", time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)}, // skips Sunday
		{"0 3 * * 7/2", "0 3 * * 0", time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)},
	}
	for _, tc := range cases {
		s, err := Parse(tc.expr)
		if err != nil {
			t.Fatalf("Parse(%q) = %v", tc.expr, err)
		}
		eq, err := Parse(tc.equiv)
		if err != nil {
			t.Fatalf("Parse(%q) = %v", tc.equiv, err)
		}
		if got := s.Next(sat); !got.Equal(tc.wantNext) {
			t.Errorf("%q Next(%v) = %v, want %v", tc.expr, sat, got, tc.wantNext)
		}
		// Compare 8 consecutive firings against the equivalent 0-based expression.
		a, b := sat, sat
		for i := range 8 {
			a, b = s.Next(a), eq.Next(b)
			if !a.Equal(b) {
				t.Fatalf("%q vs %q diverged at step %d: %v vs %v", tc.expr, tc.equiv, i, a, b)
			}
		}
	}
}

func TestNewSchedulerUsesTheSameParser(t *testing.T) {
	c := New()
	if _, err := c.AddFunc("0 3 * * *", func() {}); err != nil {
		t.Fatalf("AddFunc(valid) = %v", err)
	}
	if _, err := c.AddFunc("0 3 * * 7", func() {}); err != nil {
		t.Fatalf("AddFunc(sunday 7) = %v", err)
	}
	if _, err := c.AddFunc("0 3 * * 5-7", func() {}); err != nil {
		t.Fatalf("AddFunc(range 5-7) = %v", err)
	}
	if _, err := c.AddFunc("@daily", func() {}); err == nil {
		t.Fatal("AddFunc(@daily) must be rejected by the five-field parser")
	}
}
