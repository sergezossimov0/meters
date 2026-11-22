package domain

import "time"

// Granularity is how consumption is split: by days or by months.
type Granularity string

// Granularities.
const (
	GranularityDay   Granularity = "day"
	GranularityMonth Granularity = "month"
)

// Period limits: a year of days or ten years of months per request.
const (
	MaxDayPeriods   = 366
	MaxMonthPeriods = 120
	dateLayout      = "2006-01-02"
)

// ParseGranularity accepts "day" and "month".
func ParseGranularity(s string) (Granularity, error) {
	switch g := Granularity(s); g {
	case GranularityDay, GranularityMonth:
		return g, nil
	}
	return "", Invalidf("granularity must be day or month")
}

// ParseDate reads "YYYY-MM-DD" as the start of that day in loc.
func ParseDate(field, s string, loc *time.Location) (time.Time, error) {
	t, err := time.ParseInLocation(dateLayout, s, loc)
	if err != nil {
		return time.Time{}, Invalidf("%s must be a date YYYY-MM-DD", field)
	}
	return t, nil
}

// Boundaries splits [from, to) at the starts of days or months in from's
// location and returns from, every start in between, and to. The first and
// the last month may be partial. Days are counted by the calendar, not by
// 24 h, so a day with a daylight saving shift is still one day.
func Boundaries(from, to time.Time, g Granularity) ([]time.Time, error) {
	limit := MaxDayPeriods
	if g == GranularityMonth {
		limit = MaxMonthPeriods
	}
	if !from.Before(to) {
		return nil, Invalidf("from must be before to")
	}
	out := []time.Time{from}
	for t := from; ; {
		y, m, d := t.Date()
		if g == GranularityMonth {
			t = time.Date(y, m+1, 1, 0, 0, 0, 0, from.Location())
		} else {
			t = time.Date(y, m, d+1, 0, 0, 0, 0, from.Location())
		}
		if !t.Before(to) {
			out = append(out, to)
			break
		}
		out = append(out, t)
		if len(out) > limit {
			return nil, Invalidf("the period is longer than %d %ss", limit, g)
		}
	}
	return out, nil
}

// Period is the consumption over [From, To).
type Period struct {
	From, To    time.Time
	Consumption Value
}

// ConsumptionReport is a device's consumption split by days or months.
type ConsumptionReport struct {
	Unit        string // "" for a device not yet approved
	Granularity Granularity
	Periods     []Period // boundaries in TIMEZONE
}

// Consumption turns the counts at the boundaries into periods (spec п. 8.2):
// consumption over [A, B) is the count at B minus the count at A. Thus the
// days of a month always add up to the month. It may be negative only when
// readings arrived out of order; it is returned as is, or the sum would
// break. counts[i] is the count at bounds[i].
func Consumption(bounds []time.Time, counts []Value) []Period {
	out := make([]Period, 0, max(len(bounds)-1, 0))
	for i := 1; i < len(bounds) && i < len(counts); i++ {
		out = append(out, Period{From: bounds[i-1], To: bounds[i], Consumption: counts[i] - counts[i-1]})
	}
	return out
}
