package domain

import (
	"errors"
	"math/rand/v2"
	"slices"
	"sort"
	"strconv"
	"testing"
	"time"
)

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func date(t *testing.T, s string, loc *time.Location) time.Time {
	t.Helper()
	d, err := ParseDate("from", s, loc)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestParseGranularity(t *testing.T) {
	for _, s := range []string{"day", "month"} {
		if g, err := ParseGranularity(s); err != nil || string(g) != s {
			t.Errorf("ParseGranularity(%q) = %q, %v", s, g, err)
		}
	}
	for _, s := range []string{"", "Day", "week", "hour"} {
		if _, err := ParseGranularity(s); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseGranularity(%q): err = %v, want ErrInvalid", s, err)
		}
	}
}

func TestParseDate(t *testing.T) {
	almaty := mustLoad(t, "Asia/Almaty")
	d, err := ParseDate("from", "2026-10-01", almaty)
	if err != nil || !d.Equal(time.Date(2026, 9, 30, 19, 0, 0, 0, time.UTC)) {
		t.Errorf("2026-10-01 in Almaty = %v, %v; want the local midnight (UTC+5)", d, err)
	}
	for _, s := range []string{"", "2026-10", "2026-10-1", "2026-13-01", "2026-02-30", "2026-10-01T00:00:00Z"} {
		if _, err := ParseDate("to", s, almaty); !errors.Is(err, ErrInvalid) || err.Error() != "to must be a date YYYY-MM-DD" {
			t.Errorf("ParseDate(%q): err = %v", s, err)
		}
	}
}

func TestBoundaries(t *testing.T) {
	almaty := mustLoad(t, "Asia/Almaty")
	berlin := mustLoad(t, "Europe/Berlin")
	tests := []struct {
		name     string
		from, to string
		loc      *time.Location
		g        Granularity
		want     []string // boundaries as local dates; nil — an error
	}{
		{"one day", "2026-10-05", "2026-10-06", almaty, GranularityDay, []string{"2026-10-05", "2026-10-06"}},
		{"days over a month end", "2026-10-30", "2026-11-02", almaty, GranularityDay,
			[]string{"2026-10-30", "2026-10-31", "2026-11-01", "2026-11-02"}},
		{"days over a year end", "2026-12-31", "2027-01-02", almaty, GranularityDay,
			[]string{"2026-12-31", "2027-01-01", "2027-01-02"}},
		{"one whole month", "2026-10-01", "2026-11-01", almaty, GranularityMonth, []string{"2026-10-01", "2026-11-01"}},
		{"partial months at both ends", "2026-10-15", "2027-01-10", almaty, GranularityMonth,
			[]string{"2026-10-15", "2026-11-01", "2026-12-01", "2027-01-01", "2027-01-10"}},
		{"part of one month", "2026-10-05", "2026-10-20", almaty, GranularityMonth, []string{"2026-10-05", "2026-10-20"}},
		{"daylight saving: spring", "2026-03-28", "2026-03-31", berlin, GranularityDay,
			[]string{"2026-03-28", "2026-03-29", "2026-03-30", "2026-03-31"}},
		{"daylight saving: autumn", "2026-10-24", "2026-10-26", berlin, GranularityDay,
			[]string{"2026-10-24", "2026-10-25", "2026-10-26"}},
		{"from equals to", "2026-10-05", "2026-10-05", almaty, GranularityDay, nil},
		{"from after to", "2026-10-06", "2026-10-05", almaty, GranularityDay, nil},
		{"366 days", "2027-01-01", "2028-01-02", almaty, GranularityDay, []string{"366"}},
		{"367 days", "2027-01-01", "2028-01-03", almaty, GranularityDay, nil},
		{"120 months", "2026-01-01", "2036-01-01", almaty, GranularityMonth, []string{"120"}},
		{"121 months", "2026-01-01", "2036-02-01", almaty, GranularityMonth, nil},
		{"121 months with partial ends", "2026-01-15", "2036-01-10", almaty, GranularityMonth, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Boundaries(date(t, tt.from, tt.loc), date(t, tt.to, tt.loc), tt.g)
			switch {
			case tt.want == nil:
				if !errors.Is(err, ErrInvalid) {
					t.Errorf("err = %v, want ErrInvalid", err)
				}
				return
			case err != nil:
				t.Fatalf("unexpected error %v", err)
			case len(tt.want) == 1: // only the number of periods
				if n := len(got) - 1; tt.want[0] != strconv.Itoa(n) {
					t.Errorf("%d periods, want %s", n, tt.want[0])
				}
				return
			}
			var dates []string
			for _, b := range got {
				if h, m, s := b.Clock(); h != 0 || m != 0 || s != 0 || b.Location() != tt.loc {
					t.Errorf("boundary %v is not a local midnight", b)
				}
				dates = append(dates, b.Format(dateLayout))
			}
			if !slices.Equal(dates, tt.want) {
				t.Errorf("boundaries %v, want %v", dates, tt.want)
			}
		})
	}
}

func TestConsumption(t *testing.T) {
	b := []time.Time{now, now.Add(time.Hour), now.Add(2 * time.Hour), now.Add(3 * time.Hour)}
	got := Consumption(b, []Value{1000, 1500, 1500, 1200})
	want := []Value{500, 0, -300}
	if len(got) != 3 {
		t.Fatalf("%d periods, want 3", len(got))
	}
	for i, p := range got {
		if p.Consumption != want[i] || !p.From.Equal(b[i]) || !p.To.Equal(b[i+1]) {
			t.Errorf("period %d = %+v, want %v over [%v, %v)", i, p, want[i], b[i], b[i+1])
		}
	}
	if got := Consumption(b[:1], []Value{1}); len(got) != 0 {
		t.Errorf("one boundary gives %v, want no periods", got)
	}
}

// The property of spec п. 8.2: whatever the readings — gaps, decreases,
// readings before activation — the days of a month add up to the month.
func TestConsumption_DaysAddUpToTheMonth(t *testing.T) {
	almaty := mustLoad(t, "Asia/Almaty")
	monthFrom, monthTo := date(t, "2026-10-01", almaty), date(t, "2026-11-01", almaty)
	r := rand.New(rand.NewPCG(1, 2))
	for run := range 200 {
		// Readings from mid-September to mid-November, with gaps.
		var rs []Reading
		var v Value = 5000
		for ts := monthFrom.AddDate(0, 0, -15); ts.Before(monthTo.AddDate(0, 0, 15)); ts = ts.Add(time.Hour) {
			if r.IntN(10) == 0 {
				continue // a gap
			}
			v += Value(r.IntN(100))
			dec := r.IntN(50) == 0 // a rollback, flagged on ingest
			rs = append(rs, Reading{MeasuredAt: ts, Value: v - Value(dec2int(dec)*1000), IsDecrease: dec})
		}
		activated := monthFrom.Add(time.Duration(r.IntN(40*24)-5*24) * time.Hour)
		counts := func(bounds []time.Time) []Value {
			out := make([]Value, len(bounds))
			for i, b := range bounds {
				out[i] = CountAt(1000, &activated, lastBefore(rs, b), b)
			}
			return out
		}
		total := func(g Granularity) Value {
			bounds, err := Boundaries(monthFrom, monthTo, g)
			if err != nil {
				t.Fatal(err)
			}
			var sum Value
			for _, p := range Consumption(bounds, counts(bounds)) {
				sum += p.Consumption
			}
			return sum
		}
		if days, month := total(GranularityDay), total(GranularityMonth); days != month {
			t.Fatalf("run %d: days add up to %v, the month is %v", run, days, month)
		}
	}
}

func dec2int(b bool) int {
	if b {
		return 1
	}
	return 0
}

// lastBefore is what storage returns: the last unflagged reading before t.
func lastBefore(rs []Reading, t time.Time) *Value {
	i := sort.Search(len(rs), func(i int) bool { return !rs[i].MeasuredAt.Before(t) })
	for i--; i >= 0; i-- {
		if !rs[i].IsDecrease {
			return &rs[i].Value
		}
	}
	return nil
}
