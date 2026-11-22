package domain

import (
	"slices"
	"time"
)

// AnomalyCode names a rule of spec п. 8.1.
type AnomalyCode string

// Anomaly codes.
const (
	// AnomalyNoData: an active device has sent nothing for NoDataAfter
	// (found by the background worker).
	AnomalyNoData AnomalyCode = "no_data"
	// AnomalyDecrease: a reading below the reference (found on ingest);
	// only the admin closes it.
	AnomalyDecrease AnomalyCode = "decrease"
	// AnomalyLowBattery: the battery is below LowBatteryOpen (on ingest).
	AnomalyLowBattery AnomalyCode = "low_battery"
	// AnomalyDeviceError: the device reported an error code (on ingest).
	AnomalyDeviceError AnomalyCode = "device_error"
)

// AnomalyStatus is open until an admin or the rule itself resolves it.
type AnomalyStatus string

// Anomaly statuses.
const (
	AnomalyOpen     AnomalyStatus = "open"
	AnomalyResolved AnomalyStatus = "resolved"
)

// Anomaly thresholds (spec п. 8.1). The battery opens below 15 % and closes
// only at 20 % or more: a charge wobbling around 15 % must not open and close
// an anomaly over and over.
const (
	LowBatteryOpen  = 15
	LowBatteryClose = 20
	NoDataAfter     = 48 * time.Hour
)

// Anomaly is a problem found with a device. While one is open, no other with
// the same code opens for that device. StartedAt is when the problem began
// (the reading, the reported state, the last reading before the silence),
// not when it was noticed: billing (L7) looks for anomalies within a month.
type Anomaly struct {
	ID         int64
	DeviceID   int64
	Serial     string // filled by reads
	Code       AnomalyCode
	Status     AnomalyStatus
	StartedAt  time.Time
	ResolvedAt *time.Time
	Details    map[string]any // stored as jsonb: the value, the charge, the codes…
}

// DeviceStateRecord is the stored last technical state of a device
// (device_status, spec п. 6.1).
type DeviceStateRecord struct {
	DeviceState
	ReportedAt time.Time // the moment the state belongs to
	UpdatedAt  time.Time // when the server stored it
}

// StateRules applies the state rules of spec п. 8.1 to a state that has
// just been accepted: which anomalies it opens and which it resolves. A
// field not sent decides nothing; a charge of 15–19 % decides nothing
// either (the gap between the thresholds).
func StateRules(s DeviceState) (open, resolve []AnomalyCode) {
	if p := s.BatteryPct; p != nil {
		switch {
		case *p < LowBatteryOpen:
			open = append(open, AnomalyLowBattery)
		case *p >= LowBatteryClose:
			resolve = append(resolve, AnomalyLowBattery)
		}
	}
	if p := s.ErrorCodes; p != nil {
		if len(*p) > 0 {
			open = append(open, AnomalyDeviceError)
		} else {
			resolve = append(resolve, AnomalyDeviceError)
		}
	}
	return open, resolve
}

// StateDetails is what the open anomaly records about the state that opened it.
func StateDetails(code AnomalyCode, s DeviceState) map[string]any {
	switch {
	case code == AnomalyLowBattery && s.BatteryPct != nil:
		return map[string]any{"battery_pct": *s.BatteryPct}
	case code == AnomalyDeviceError && s.ErrorCodes != nil:
		return map[string]any{"error_codes": slices.Clone(*s.ErrorCodes)}
	}
	return map[string]any{}
}

// ReportedAt is the moment an item's state belongs to (spec п. 6.1): the
// latest of its accepted readings, or the receiving time without readings.
// Readings refused as future_ts or too_old are not in the item, so a
// reading "from the future" cannot freeze the state.
func ReportedAt(it BatchItem, received time.Time) time.Time {
	if n := len(it.Readings); n > 0 {
		return it.Readings[n-1].MeasuredAt // sorted by ValidateBatch
	}
	return received.UTC().Truncate(time.Microsecond)
}

// FirstDecrease returns the earliest flagged reading among accepted ones
// (Classify returns them in time order): it opens the decrease anomaly.
func FirstDecrease(accepted []Reading) (Reading, bool) {
	for _, r := range accepted {
		if r.IsDecrease {
			return r, true
		}
	}
	return Reading{}, false
}

// ClosesNoData reports whether accepted readings end a no_data anomaly: only
// a fresh one does. An old reading sent late from a gateway's buffer would
// close it, and the worker would open it again at once.
func ClosesNoData(accepted []Reading, now time.Time) bool {
	for _, r := range accepted {
		if now.Sub(r.MeasuredAt) < NoDataAfter {
			return true
		}
	}
	return false
}
