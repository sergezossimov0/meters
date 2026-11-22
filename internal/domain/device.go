package domain

import "time"

// Gateway is a LPWAN gateway that sends readings to the server. Its API key
// is never stored, only sha256 of it (spec п. 6.1).
type Gateway struct {
	ID              int64
	Name            string
	Blocked         bool
	LastHeartbeatAt *time.Time    // any valid heartbeat, applied or not
	ReportInterval  time.Duration // from the last applied snapshot; 0 — none yet
	CreatedAt       time.Time
}

// Connection derives the gateway's link state at now.
func (g Gateway) Connection(now time.Time) Connection {
	return GatewayConnection(g.Blocked, g.LastHeartbeatAt, g.ReportInterval, now)
}

// DeviceStatus is a step of the device life cycle (spec п. 5).
type DeviceStatus string

// Device statuses.
const (
	DevicePending  DeviceStatus = "pending"
	DeviceActive   DeviceStatus = "active"
	DeviceBlocked  DeviceStatus = "blocked"
	DeviceRejected DeviceStatus = "rejected"
)

// Device is a meter known to the server. It appears as pending with the
// first batch that mentions its serial; the admin fills subtype, owner,
// address and the initial value when approving it.
type Device struct {
	ID           int64
	Serial       string
	Model        string
	Status       DeviceStatus
	SubtypeID    *int
	SubtypeCode  string // with Unit, filled by reads from the catalogue; "" until approval
	Unit         string
	OwnerID      *int64
	OwnerLogin   string // filled by reads; "" until approval
	Address      string
	InitialValue *Value
	GatewayID    int64 // the gateway the device first appeared through
	CreatedAt    time.Time
	ActivatedAt  *time.Time
	State        *DeviceStateRecord // the last technical state; nil if none was reported
}

// Reading is one stored or incoming meter reading.
type Reading struct {
	MeasuredAt time.Time
	Value      Value
	IsDecrease bool // less than the reference reading (spec п. 6.1)
}

// DeviceState is the technical state a device reports (device_status).
// Pointers tell "not sent" from "empty": a nil ErrorCodes keeps the stored
// codes, a pointer to an empty slice means "no errors".
type DeviceState struct {
	BatteryPct *int      `json:"battery_pct,omitempty"`
	RSSI       *int      `json:"rssi,omitempty"`
	ErrorCodes *[]string `json:"error_codes,omitempty"`
}
