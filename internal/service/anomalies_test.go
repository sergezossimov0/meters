package service

import (
	"errors"
	"testing"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage/memory"
)

func TestAnomalies(t *testing.T) {
	w := newDevicesWorld(t, time.UTC)
	ctx := t.Context()
	id := w.pending(t, "A")
	w.approve(t, id, "alice", "0")
	w.send(t, "b1", "A", at(time.Now().Add(-2*time.Hour), "100"), at(time.Now().Add(-time.Hour), "90")) // decrease
	s := NewAnomalies(memory.NewAnomalies(w.readings))

	for _, tt := range []struct {
		name           string
		owner          *int64
		status, device string
		want           int
	}{
		{"admin", nil, "", "", 1}, {"alice, open", &w.alice, "open", "", 1}, {"bob", &w.bob, "", "", 0},
		{"alice, by device", &w.alice, "", "1", 1}, {"resolved", nil, "resolved", "", 0},
	} {
		got, err := s.List(ctx, tt.owner, tt.status, tt.device)
		if err != nil || len(got) != tt.want {
			t.Errorf("%s: %d, %v; want %d", tt.name, len(got), err, tt.want)
		}
	}
	for _, bad := range [][2]string{{"closed", ""}, {"", "x"}, {"", "-1"}} {
		if _, err := s.List(ctx, nil, bad[0], bad[1]); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("List(%q, %q): err = %v, want ErrInvalid", bad[0], bad[1], err)
		}
	}
	if a, err := s.Resolve(ctx, 1); err != nil || a.Status != domain.AnomalyResolved {
		t.Errorf("Resolve = %+v, %v", a, err)
	}
	if _, err := s.Resolve(ctx, 99); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown: err = %v, want ErrNotFound", err)
	}
}
