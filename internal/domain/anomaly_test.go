package domain

import (
	"reflect"
	"slices"
	"testing"
	"time"
)

func intp(v int) *int { return &v }

func codesp(c ...string) *[]string {
	if c == nil {
		c = []string{}
	}
	return &c
}

func TestStateRules(t *testing.T) {
	tests := []struct {
		name          string
		state         DeviceState
		open, resolve []AnomalyCode
	}{
		{"nothing sent", DeviceState{}, nil, nil},
		{"battery 0", DeviceState{BatteryPct: intp(0)}, []AnomalyCode{AnomalyLowBattery}, nil},
		{"battery 14", DeviceState{BatteryPct: intp(14)}, []AnomalyCode{AnomalyLowBattery}, nil},
		{"battery 15: the gap", DeviceState{BatteryPct: intp(15)}, nil, nil},
		{"battery 19: the gap", DeviceState{BatteryPct: intp(19)}, nil, nil},
		{"battery 20", DeviceState{BatteryPct: intp(20)}, nil, []AnomalyCode{AnomalyLowBattery}},
		{"battery 100", DeviceState{BatteryPct: intp(100)}, nil, []AnomalyCode{AnomalyLowBattery}},
		{"only rssi", DeviceState{RSSI: intp(-140)}, nil, nil},
		{"error codes", DeviceState{ErrorCodes: codesp("E07")}, []AnomalyCode{AnomalyDeviceError}, nil},
		{"empty error list", DeviceState{ErrorCodes: codesp()}, nil, []AnomalyCode{AnomalyDeviceError}},
		{"both open", DeviceState{BatteryPct: intp(3), ErrorCodes: codesp("E1", "E2")},
			[]AnomalyCode{AnomalyLowBattery, AnomalyDeviceError}, nil},
		{"one opens, one resolves", DeviceState{BatteryPct: intp(80), ErrorCodes: codesp("E1")},
			[]AnomalyCode{AnomalyDeviceError}, []AnomalyCode{AnomalyLowBattery}},
	}
	for _, tt := range tests {
		open, resolve := StateRules(tt.state)
		if !slices.Equal(open, tt.open) || !slices.Equal(resolve, tt.resolve) {
			t.Errorf("%s: open %v, resolve %v; want %v, %v", tt.name, open, resolve, tt.open, tt.resolve)
		}
	}
}

func TestStateDetails(t *testing.T) {
	s := DeviceState{BatteryPct: intp(9), ErrorCodes: codesp("E07")}
	if got := StateDetails(AnomalyLowBattery, s); !reflect.DeepEqual(got, map[string]any{"battery_pct": 9.0}) {
		t.Errorf("low_battery details %v", got)
	}
	got := StateDetails(AnomalyDeviceError, s)
	if !reflect.DeepEqual(got, map[string]any{"error_codes": []any{"E07"}}) {
		t.Errorf("device_error details %v", got)
	}
	(*s.ErrorCodes)[0] = "changed"
	if got["error_codes"].([]any)[0] != "E07" {
		t.Error("details must not share the codes slice")
	}
	if got := StateDetails(AnomalyDecrease, s); got == nil || len(got) != 0 {
		t.Errorf("other code: %v, want an empty non-nil map", got)
	}
}

func TestMergeState(t *testing.T) {
	stored := &DeviceState{BatteryPct: intp(80), RSSI: intp(-100), ErrorCodes: codesp("E1")}
	tests := []struct {
		name string
		prev *DeviceState
		next DeviceState
		want *DeviceState
	}{
		{"nothing over nothing", nil, DeviceState{}, nil},
		{"nil fields keep the stored ones", stored, DeviceState{RSSI: intp(-90)},
			&DeviceState{BatteryPct: intp(80), RSSI: intp(-90), ErrorCodes: codesp("E1")}},
		{"an empty error list clears the codes", stored, DeviceState{ErrorCodes: codesp()},
			&DeviceState{BatteryPct: intp(80), RSSI: intp(-100), ErrorCodes: codesp()}},
		{"0 % is a value, not absence", stored, DeviceState{BatteryPct: intp(0)},
			&DeviceState{BatteryPct: intp(0), RSSI: intp(-100), ErrorCodes: codesp("E1")}},
		{"first state", nil, DeviceState{BatteryPct: intp(50)}, &DeviceState{BatteryPct: intp(50)}},
	}
	for _, tt := range tests {
		if got := MergeState(tt.prev, tt.next); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
	}
	if *stored.RSSI != -100 {
		t.Error("MergeState changed the stored state")
	}
}

func TestReportedAt(t *testing.T) {
	b, _, err := ValidateBatch(BatchRequest{BatchID: "b", Items: []ItemRequest{
		{DeviceSerial: "A", Model: "M", Readings: []ReadingRequest{
			{MeasuredAt: now.Add(-3 * time.Hour), Value: "1"},
			{MeasuredAt: now.Add(time.Hour), Value: "3"}, // future_ts: left out
			{MeasuredAt: now.Add(-time.Hour), Value: "2"},
		}},
		{DeviceSerial: "B", Model: "M", DeviceStatus: &DeviceState{BatteryPct: intp(50)}},
	}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := ReportedAt(b.Items[0], now); !got.Equal(now.Add(-time.Hour)) {
		t.Errorf("with readings: %v, want the latest accepted one", got)
	}
	received := now.Add(123456789 * time.Nanosecond)
	if got := ReportedAt(b.Items[1], received); !got.Equal(received.Truncate(time.Microsecond)) || got.Location() != time.UTC {
		t.Errorf("without readings: %v, want the receiving time in UTC, in microseconds", got)
	}
}

func TestFirstDecrease(t *testing.T) {
	rs := []Reading{
		{MeasuredAt: now, Value: 100},
		{MeasuredAt: now.Add(time.Hour), Value: 90, IsDecrease: true},
		{MeasuredAt: now.Add(2 * time.Hour), Value: 91, IsDecrease: true},
	}
	if r, ok := FirstDecrease(rs); !ok || r.Value != 90 {
		t.Errorf("FirstDecrease = %v, %v; want 90", r, ok)
	}
	if _, ok := FirstDecrease(rs[:1]); ok {
		t.Error("no flagged reading, but found one")
	}
}

func TestClosesNoData(t *testing.T) {
	old := Reading{MeasuredAt: now.Add(-NoDataAfter)}
	fresh := Reading{MeasuredAt: now.Add(-NoDataAfter + time.Second)}
	switch {
	case ClosesNoData(nil, now):
		t.Error("no readings closed no_data")
	case ClosesNoData([]Reading{old}, now):
		t.Error("a reading exactly 48 h old closed no_data")
	case !ClosesNoData([]Reading{old, fresh}, now):
		t.Error("a reading younger than 48 h did not close no_data")
	}
}

func TestReadingChanges(t *testing.T) {
	fresh := now.Add(-time.Hour)
	got := ReadingChanges(7, []Reading{
		{MeasuredAt: fresh, Value: 90, IsDecrease: true},
		{MeasuredAt: fresh.Add(time.Minute), Value: 80, IsDecrease: true},
	}, now)
	want := []AnomalyChange{
		{DeviceID: 7, Code: AnomalyDecrease, Open: true, StartedAt: fresh,
			Details: map[string]any{"measured_at": fresh.Format(DetailsTime), "value": "0.090"}},
		{DeviceID: 7, Code: AnomalyNoData},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ReadingChanges = %+v\n want %+v", got, want)
	}
	old := []Reading{{MeasuredAt: now.Add(-50 * time.Hour), Value: 1}}
	if got := ReadingChanges(7, old, now); len(got) != 0 {
		t.Errorf("an old unflagged reading: %+v, want nothing", got)
	}
}

func TestStateChanges(t *testing.T) {
	at := now.Add(-time.Hour)
	got := StateChanges(7, DeviceState{BatteryPct: intp(10), ErrorCodes: codesp()}, at)
	want := []AnomalyChange{
		{DeviceID: 7, Code: AnomalyLowBattery, Open: true, StartedAt: at, Details: map[string]any{"battery_pct": 10.0}},
		{DeviceID: 7, Code: AnomalyDeviceError},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("StateChanges = %+v\n want %+v", got, want)
	}
}

func TestAcceptState(t *testing.T) {
	stored := &DeviceStateRecord{DeviceState: DeviceState{BatteryPct: intp(80), ErrorCodes: codesp("E1")}, ReportedAt: now}
	tests := []struct {
		name   string
		stored *DeviceStateRecord
		in     DeviceState
		at     time.Time
		want   *DeviceState // nil: not accepted
	}{
		{"first state: no error list means none", nil, DeviceState{RSSI: intp(-90)}, now,
			&DeviceState{RSSI: intp(-90), ErrorCodes: codesp()}},
		{"later state merges", stored, DeviceState{RSSI: intp(-90)}, now.Add(time.Second),
			&DeviceState{BatteryPct: intp(80), RSSI: intp(-90), ErrorCodes: codesp("E1")}},
		{"same moment is not newer", stored, DeviceState{BatteryPct: intp(10)}, now, nil},
		{"earlier state is dropped", stored, DeviceState{BatteryPct: intp(10)}, now.Add(-time.Hour), nil},
		{"nothing to store", nil, DeviceState{}, now, nil},
	}
	for _, tt := range tests {
		got, ok := AcceptState(tt.stored, tt.in, tt.at)
		if ok != (tt.want != nil) || (ok && !reflect.DeepEqual(got, *tt.want)) {
			t.Errorf("%s: %+v, %v; want %+v", tt.name, got, ok, tt.want)
		}
	}
}

func TestNoDataChange(t *testing.T) {
	last := time.Date(2026, 11, 20, 23, 0, 0, 123456000, time.FixedZone("+05", 5*3600))
	got := NoDataChange(3, last)
	want := AnomalyChange{DeviceID: 3, Code: AnomalyNoData, Open: true, StartedAt: last,
		Details: map[string]any{"last_reading_at": "2026-11-20T18:00:00.123456Z"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("NoDataChange = %+v\n want %+v", got, want)
	}
}
