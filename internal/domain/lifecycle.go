package domain

import (
	"strings"
	"time"
	"unicode/utf8"
)

// DeviceAction is an admin's command on a device (spec п. 5, 6.2).
type DeviceAction string

// Device actions.
const (
	ActionApprove DeviceAction = "approve"
	ActionReject  DeviceAction = "reject"
	ActionBlock   DeviceAction = "block"
	ActionUnblock DeviceAction = "unblock"
)

// transitions: the status each action needs and the one it leads to.
var transitions = map[DeviceAction]struct{ from, to DeviceStatus }{
	ActionApprove: {DevicePending, DeviceActive},
	ActionReject:  {DevicePending, DeviceRejected},
	ActionBlock:   {DeviceActive, DeviceBlocked},
	ActionUnblock: {DeviceBlocked, DeviceActive},
}

// Transition tells what action does to a device in status from (spec п. 5):
//
//	pending ──approve──▶ active ◀──block / unblock──▶ blocked
//	pending ──reject───▶ rejected
//
// repeat is true when the device is already where the action leads (block
// of a blocked device): nothing to write, and not an error, as with
// gateways. Approving an active device is not a repeat but ErrWrongStatus:
// it may come with other owner or initial value. Any other status gives
// ErrWrongStatus, an unknown action ErrInvalid.
func Transition(from DeviceStatus, action DeviceAction) (to DeviceStatus, repeat bool, err error) {
	t, ok := transitions[action]
	switch {
	case !ok:
		return "", false, Invalidf("unknown device action %q", action)
	case from == t.from:
		return t.to, false, nil
	case from == t.to && action != ActionApprove:
		return t.to, true, nil
	}
	return "", false, WrongStatusf("cannot %s a device in status %s", action, from)
}

// MaxAddressLen bounds the device address, in characters.
const MaxAddressLen = 200

// Approval is what the admin gives when approving a device (spec п. 5, 6.2).
// Whether the subtype and the owner exist is checked by storage.
type Approval struct {
	SubtypeCode  string
	OwnerLogin   string // normalized
	Address      string // trimmed
	InitialValue Value  // the installer's reading at installation
}

// NewApproval checks and normalizes the admin's input. Every format error is
// an InvalidError naming the field (400).
func NewApproval(subtypeCode, ownerLogin, address, initialValue string) (Approval, error) {
	if err := ValidateCode(subtypeCode); err != nil {
		return Approval{}, Invalidf("subtype_code: %v", err)
	}
	login, err := NormalizeLogin(ownerLogin)
	if err != nil {
		return Approval{}, Invalidf("owner_login: %v", err)
	}
	addr := strings.TrimSpace(address)
	if addr == "" || utf8.RuneCountInString(addr) > MaxAddressLen {
		return Approval{}, Invalidf("address must be 1 to %d characters", MaxAddressLen)
	}
	v, err := ParseValue(initialValue)
	if err != nil {
		return Approval{}, Invalidf("initial_value: %v", err)
	}
	return Approval{SubtypeCode: subtypeCode, OwnerLogin: login, Address: addr, InitialValue: v}, nil
}

// CountAt is the meter count at moment t (spec п. 8.2): the last reading
// without the decrease flag measured before t (before; nil if none), or the
// initial value if there is none. Up to activation the count is always the
// initial value, so nothing is consumed before the device was approved,
// even by readings measured earlier and delivered later from the gateway's
// buffer. A device never approved (activatedAt nil) consumes nothing.
func CountAt(initial Value, activatedAt *time.Time, before *Value, t time.Time) Value {
	if activatedAt == nil || !t.After(*activatedAt) || before == nil {
		return initial
	}
	return *before
}
