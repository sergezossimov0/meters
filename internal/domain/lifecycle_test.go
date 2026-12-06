package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTransition(t *testing.T) {
	const ok, rep, wrong = "ok", "repeat", "wrong"
	// want[action][from]: the outcome and, for ok and repeat, the new status.
	want := map[DeviceAction]map[DeviceStatus]struct {
		outcome string
		to      DeviceStatus
	}{
		ActionApprove: {
			DevicePending: {ok, DeviceActive}, DeviceActive: {wrong, ""},
			DeviceBlocked: {wrong, ""}, DeviceRejected: {wrong, ""},
		},
		ActionReject: {
			DevicePending: {ok, DeviceRejected}, DeviceActive: {wrong, ""},
			DeviceBlocked: {wrong, ""}, DeviceRejected: {rep, DeviceRejected},
		},
		ActionBlock: {
			DevicePending: {wrong, ""}, DeviceActive: {ok, DeviceBlocked},
			DeviceBlocked: {rep, DeviceBlocked}, DeviceRejected: {wrong, ""},
		},
		ActionUnblock: {
			DevicePending: {wrong, ""}, DeviceActive: {rep, DeviceActive},
			DeviceBlocked: {ok, DeviceActive}, DeviceRejected: {wrong, ""},
		},
	}
	for action, byFrom := range want {
		for from, w := range byFrom {
			to, repeat, err := Transition(from, action)
			var got string
			switch {
			case errors.Is(err, ErrWrongStatus):
				got = wrong
			case err != nil:
				t.Errorf("%s from %s: unexpected error %v", action, from, err)
				continue
			case repeat:
				got = rep
			default:
				got = ok
			}
			if got != w.outcome || to != w.to {
				t.Errorf("%s from %s = %q, %v; want %q, %q", action, from, to, got, w.to, w.outcome)
			}
			if got == wrong && !strings.Contains(err.Error(), string(from)) {
				t.Errorf("%s from %s: the error %q must name the status", action, from, err)
			}
		}
	}
	if _, _, err := Transition(DevicePending, "delete"); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown action: err = %v, want ErrInvalid", err)
	}
}

func TestNewApproval(t *testing.T) {
	long := strings.Repeat("ж", MaxAddressLen)
	tests := []struct {
		name                             string
		subtype, owner, address, initial string
		wantErr                          string // "" — valid
	}{
		{"valid", "cold_water", "Ivan.Petrov", "  ул. Абая 1, кв. 5 ", "123.456", ""},
		{"address of 200 characters", "cold_water", "ivan", long, "0", ""},
		{"address of 201 characters", "cold_water", "ivan", long + "ж", "0", "address"},
		{"empty address", "cold_water", "ivan", "", "0", "address"},
		{"address of spaces", "cold_water", "ivan", " \t ", "0", "address"},
		{"bad subtype code", "Cold Water", "ivan", "a", "0", "subtype_code"},
		{"bad owner login", "cold_water", "iv", "a", "0", "owner_login"},
		{"negative initial value", "cold_water", "ivan", "a", "-1", "initial_value"},
		{"initial value with 4 fraction digits", "cold_water", "ivan", "a", "1.0001", "initial_value"},
		{"empty initial value", "cold_water", "ivan", "a", "", "initial_value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewApproval(tt.subtype, tt.owner, tt.address, tt.initial)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want ErrInvalid about %s", err, tt.wantErr)
			}
		})
	}
	a, _ := NewApproval("cold_water", "Ivan.Petrov", "  ул. Абая 1, кв. 5 ", "123.456")
	if a != (Approval{SubtypeCode: "cold_water", OwnerLogin: "ivan.petrov", Address: "ул. Абая 1, кв. 5", InitialValue: 123456}) {
		t.Errorf("normalized approval %+v", a)
	}
}

func TestCountAt(t *testing.T) {
	act := now
	v := func(x Value) *Value { return &x }
	tests := []struct {
		name      string
		activated *time.Time
		before    *Value
		at        time.Time
		want      Value
	}{
		{"never approved", nil, v(500), now.Add(time.Hour), 100},
		{"before activation", &act, v(500), now.Add(-time.Hour), 100},
		{"exactly at activation", &act, v(500), now, 100},
		{"after activation", &act, v(500), now.Add(time.Nanosecond), 500},
		{"after activation, no readings", &act, nil, now.Add(time.Hour), 100},
	}
	for _, tt := range tests {
		if got := CountAt(100, tt.activated, tt.before, tt.at); got != tt.want {
			t.Errorf("%s: CountAt = %v, want %v", tt.name, got, tt.want)
		}
	}
}
