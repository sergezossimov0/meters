package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
	"github.com/sergezossimov0/meters/internal/storage/memory"
)

// devicesWorld is the service over memory storage with a subtype
// cold_water (m3), customers alice and bob and one gateway.
type devicesWorld struct {
	s          *Devices
	ingest     *Ingest
	repo       storage.DeviceRepository
	readings   *memory.Readings
	users      *memory.Users
	types      *memory.MeterTypes
	alice, bob int64
}

func newDevicesWorld(t *testing.T, loc *time.Location) devicesWorld {
	t.Helper()
	readings, users, types := memory.NewReadings(), memory.NewUsers(), memory.NewMeterTypes()
	if _, err := types.CreateType(t.Context(), domain.MeterType{Code: "water", Name: "Вода"}); err != nil {
		t.Fatal(err)
	}
	if _, err := types.CreateSubtype(t.Context(), "water", domain.MeterSubtype{Code: "cold_water", Name: "Холодная", Unit: "m3"}); err != nil {
		t.Fatal(err)
	}
	user := func(login string) int64 {
		u, err := users.Create(t.Context(), domain.User{Login: login, PasswordHash: "x", Role: domain.RoleCustomer})
		if err != nil {
			t.Fatal(err)
		}
		return u.ID
	}
	repo := memory.NewDevices(readings, users, types)
	return devicesWorld{s: NewDevices(repo, loc), ingest: NewIngest(readings), repo: repo, readings: readings,
		users: users, types: types, alice: user("alice"), bob: user("bob")}
}

// send ingests readings of serial; the result is returned unchecked.
func (w devicesWorld) send(t *testing.T, batchID, serial string, rs ...domain.ReadingRequest) domain.BatchResult {
	t.Helper()
	res, _, err := w.ingest.Batch(t.Context(), 1, domain.BatchRequest{BatchID: batchID, Items: []domain.ItemRequest{{
		DeviceSerial: serial, Model: "WM-1", Readings: rs, DeviceStatus: &domain.DeviceState{},
	}}})
	if err != nil {
		t.Fatalf("Batch(%s): %v", batchID, err)
	}
	return res
}

// pending creates a pending device and returns its id.
func (w devicesWorld) pending(t *testing.T, serial string) int64 {
	t.Helper()
	w.send(t, "create-"+serial, serial)
	d, ok := w.readings.Device(serial)
	if !ok {
		t.Fatalf("%s not created", serial)
	}
	return d.ID
}

func (w devicesWorld) approve(t *testing.T, id int64, owner, initial string) domain.Device {
	t.Helper()
	d, err := w.s.Approve(t.Context(), id, "cold_water", owner, "ул. Абая 1", initial)
	if err != nil {
		t.Fatalf("Approve(%d): %v", id, err)
	}
	return d
}

func at(ts time.Time, v string) domain.ReadingRequest {
	return domain.ReadingRequest{MeasuredAt: ts, Value: v}
}

func TestDevices_LifeCycle(t *testing.T) {
	w := newDevicesWorld(t, time.UTC)
	ctx := t.Context()
	wantStatus := func(step string, d domain.Device, err error, want domain.DeviceStatus) {
		t.Helper()
		if err != nil || d.Status != want {
			t.Errorf("%s: %s, %v; want %s", step, d.Status, err, want)
		}
	}
	wantErr := func(step string, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Errorf("%s: err = %v, want %v", step, err, want)
		}
	}

	// pending → rejected; a second reject is a repeat; nothing else applies.
	r := w.pending(t, "R")
	d, err := w.s.Reject(ctx, r)
	wantStatus("reject", d, err, domain.DeviceRejected)
	d, err = w.s.Reject(ctx, r)
	wantStatus("reject again", d, err, domain.DeviceRejected)
	_, err = w.s.Approve(ctx, r, "cold_water", "alice", "a", "0")
	wantErr("approve a rejected device", err, domain.ErrWrongStatus)
	_, err = w.s.Block(ctx, r)
	wantErr("block a rejected device", err, domain.ErrWrongStatus)

	// pending → active ⇄ blocked; repeats are no errors, approve again is.
	a := w.pending(t, "A")
	_, err = w.s.Block(ctx, a)
	wantErr("block a pending device", err, domain.ErrWrongStatus)
	d = w.approve(t, a, "Alice", "1.5")
	if d.Status != domain.DeviceActive || d.OwnerLogin != "alice" || *d.InitialValue != 1500 {
		t.Errorf("approved %+v", d)
	}
	_, err = w.s.Approve(ctx, a, "cold_water", "bob", "a", "0")
	wantErr("approve again", err, domain.ErrWrongStatus)
	_, err = w.s.Reject(ctx, a)
	wantErr("reject an active device", err, domain.ErrWrongStatus)
	d, err = w.s.Unblock(ctx, a)
	wantStatus("unblock an active device", d, err, domain.DeviceActive)
	d, err = w.s.Block(ctx, a)
	wantStatus("block", d, err, domain.DeviceBlocked)
	d, err = w.s.Block(ctx, a)
	wantStatus("block again", d, err, domain.DeviceBlocked)
	if res := w.send(t, "b1", "A", at(time.Now().Add(-time.Hour), "2")); len(res.Rejected) != 1 ||
		res.Rejected[0].Reason != domain.ReasonDeviceBlocked {
		t.Errorf("reading of a blocked device: %+v", res)
	}
	d, err = w.s.Unblock(ctx, a)
	wantStatus("unblock", d, err, domain.DeviceActive)
	if res := w.send(t, "b2", "A", at(time.Now().Add(-time.Hour), "2")); res.Accepted != 1 {
		t.Errorf("reading after unblocking: %+v", res)
	}

	// Errors of the input and of the references.
	p := w.pending(t, "P")
	_, err = w.s.Approve(ctx, p, "cold_water", "alice", "", "0")
	wantErr("empty address", err, domain.ErrInvalid)
	_, err = w.s.Approve(ctx, p, "hot_water", "alice", "a", "0")
	wantErr("unknown subtype", err, domain.ErrBadReference)
	_, err = w.s.Approve(ctx, p, "cold_water", "nobody", "a", "0")
	wantErr("unknown owner", err, domain.ErrBadReference)
	for name, f := range map[string]func(context.Context, int64) (domain.Device, error){
		"reject": w.s.Reject, "block": w.s.Block, "unblock": w.s.Unblock,
	} {
		_, err = f(ctx, 999)
		wantErr(name+" of an unknown device", err, domain.ErrNotFound)
	}
	_, err = w.s.Approve(ctx, 999, "cold_water", "alice", "a", "0")
	wantErr("approve of an unknown device", err, domain.ErrNotFound)
}

// racyRepo changes the device behind the service's back once: between its
// read and its write, as a parallel request would.
type racyRepo struct {
	storage.DeviceRepository
	interfere func()
}

func (r *racyRepo) SetStatus(ctx context.Context, id int64, from, to domain.DeviceStatus) (domain.Device, error) {
	if f := r.interfere; f != nil {
		r.interfere = nil
		f()
	}
	return r.DeviceRepository.SetStatus(ctx, id, from, to)
}

// The device changed between read and write: the service decides again on
// the new status.
func TestDevices_StatusChangedMeanwhile(t *testing.T) {
	w := newDevicesWorld(t, time.UTC)
	id := w.pending(t, "A")
	w.approve(t, id, "alice", "0")

	// Someone blocks it first: block becomes a repeat.
	repo := &racyRepo{DeviceRepository: w.repo}
	repo.interfere = func() { _, _ = w.repo.SetStatus(t.Context(), id, domain.DeviceActive, domain.DeviceBlocked) }
	s := NewDevices(repo, time.UTC)
	if d, err := s.Block(t.Context(), id); err != nil || d.Status != domain.DeviceBlocked {
		t.Errorf("block after a parallel block = %s, %v; want blocked", d.Status, err)
	}

	// Someone unblocks it first: unblock becomes a repeat too.
	repo.interfere = func() { _, _ = w.repo.SetStatus(t.Context(), id, domain.DeviceBlocked, domain.DeviceActive) }
	if d, err := s.Unblock(t.Context(), id); err != nil || d.Status != domain.DeviceActive {
		t.Errorf("unblock after a parallel unblock = %s, %v; want active", d.Status, err)
	}
}

func TestDevices_ListAndGet(t *testing.T) {
	w := newDevicesWorld(t, time.UTC)
	ctx := t.Context()
	a := w.approve(t, w.pending(t, "A"), "alice", "0")
	b := w.approve(t, w.pending(t, "B"), "bob", "0")
	p := w.pending(t, "P")
	if _, err := w.s.Block(ctx, b.ID); err != nil {
		t.Fatal(err)
	}

	ids := func(owner *int64, status string) []int64 {
		t.Helper()
		list, err := w.s.List(ctx, owner, status)
		if err != nil {
			t.Fatalf("List(%v, %q): %v", owner, status, err)
		}
		var out []int64
		for _, d := range list {
			out = append(out, d.ID)
		}
		return out
	}
	if got := ids(nil, ""); !slices.Equal(got, []int64{a.ID, b.ID, p}) {
		t.Errorf("admin sees %v", got)
	}
	if got := ids(nil, "pending"); !slices.Equal(got, []int64{p}) {
		t.Errorf("admin, pending: %v", got)
	}
	if got := ids(&w.alice, ""); !slices.Equal(got, []int64{a.ID}) {
		t.Errorf("alice sees %v", got)
	}
	if got := ids(&w.bob, "active"); len(got) != 0 {
		t.Errorf("bob, active: %v; his only device is blocked", got)
	}
	if _, err := w.s.List(ctx, nil, "deleted"); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("unknown status: err = %v, want ErrInvalid", err)
	}
	if _, err := w.s.Get(ctx, a.ID, &w.bob); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bob gets alice's device: err = %v, want ErrNotFound", err)
	}
	if d, err := w.s.Get(ctx, a.ID, &w.alice); err != nil || d.ID != a.ID {
		t.Errorf("alice gets her device: %+v, %v", d, err)
	}
}

func TestDevices_Readings(t *testing.T) {
	w := newDevicesWorld(t, time.UTC)
	ctx := t.Context()
	a := w.approve(t, w.pending(t, "A"), "alice", "0")
	h := time.Now().UTC().Truncate(time.Hour).Add(-10 * time.Hour)
	w.send(t, "b1", "A", at(h, "1"), at(h.Add(time.Hour), "2"), at(h.Add(2*time.Hour), "3"))
	rfc := func(t time.Time) string { return t.Format(time.RFC3339) }

	rs, err := w.s.Readings(ctx, a.ID, &w.alice, rfc(h), rfc(h.Add(2*time.Hour)))
	if err != nil || len(rs) != 2 || rs[0].Value != 1000 || rs[1].Value != 2000 {
		t.Errorf("readings [h, h+2) = %v, %v", rs, err)
	}
	if _, err := w.s.Readings(ctx, a.ID, &w.bob, rfc(h), rfc(h.Add(time.Hour))); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bob reads alice's device: err = %v, want ErrNotFound", err)
	}
	for _, tt := range []struct{ name, from, to string }{
		{"no from", "", rfc(h)},
		{"date only", "2026-10-01", rfc(h)},
		{"from = to", rfc(h), rfc(h)},
		{"from > to", rfc(h.Add(time.Hour)), rfc(h)},
		{"367 days", rfc(h), rfc(h.Add(MaxReadingsPeriod + time.Second))},
	} {
		if _, err := w.s.Readings(ctx, a.ID, nil, tt.from, tt.to); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", tt.name, err)
		}
	}
	if _, err := w.s.Readings(ctx, a.ID, nil, rfc(h), rfc(h.Add(MaxReadingsPeriod))); err != nil {
		t.Errorf("exactly 366 days: %v", err)
	}
}

// Consumption by the formula of spec п. 8.2 on a scripted history. synctest
// fixes the clock: approval happens at 2000-01-01 00:00 UTC, 06:00 in
// Almaty (UTC+6 then).
func TestDevices_Consumption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		almaty, err := time.LoadLocation("Asia/Almaty")
		if err != nil {
			t.Fatal(err)
		}
		w := newDevicesWorld(t, almaty)
		ctx := t.Context()
		t0 := time.Now()
		id := w.pending(t, "A")
		w.approve(t, id, "alice", "100")

		time.Sleep(41 * 24 * time.Hour) // all readings below are in the past now
		day := 24 * time.Hour
		res := w.send(t, "b1", "A",
			at(t0.Add(-3*day), "120"),       // measured in December, before approval
			at(t0.Add(-2*time.Hour), "150"), // measured before approval (04:00 local, Jan 1)
			at(t0.Add(5*day), "200"),
			at(t0.Add(10*day), "180"), // a rollback: flagged decrease, ignored
			at(t0.Add(40*day), "300"), // Feb 10
		)
		if res.Accepted != 5 {
			t.Fatalf("batch: %+v", res)
		}

		report := func(from, to, g string) []string {
			t.Helper()
			r, err := w.s.Consumption(ctx, id, &w.alice, from, to, g)
			if err != nil {
				t.Fatalf("Consumption(%s, %s, %s): %v", from, to, g, err)
			}
			if r.Unit != "m3" || string(r.Granularity) != g {
				t.Errorf("report header %q %q", r.Unit, r.Granularity)
			}
			var out []string
			for _, p := range r.Periods {
				out = append(out, p.From.In(almaty).Format("2006-01-02")+" "+p.Consumption.String())
			}
			return out
		}
		// December: before approval — 0, though the 120 was measured then
		// (it arrived later, from the gateway's buffer). January: from the initial 100 to
		// 200 (the flagged 180 is skipped). February: 200 → 300, though
		// January had no readings after the 6th. March: no readings — 0.
		months := report("1999-12-01", "2000-04-01", "month")
		want := []string{"1999-12-01 0.000", "2000-01-01 100.000", "2000-02-01 100.000", "2000-03-01 0.000"}
		if !slices.Equal(months, want) {
			t.Errorf("months %v\n want %v", months, want)
		}

		days := report("2000-01-01", "2000-02-01", "day")
		if len(days) != 31 {
			t.Fatalf("%d days in January", len(days))
		}
		// Jan 1: the day starts before approval (initial 100) and ends
		// after the 150 measured at 04:00. Jan 6 (06:00 local): 150 → 200.
		if days[0] != "2000-01-01 50.000" || days[5] != "2000-01-06 50.000" {
			t.Errorf("Jan 1 and 6: %s, %s", days[0], days[5])
		}
		var sum domain.Value
		r, _ := w.s.Consumption(ctx, id, nil, "2000-01-01", "2000-02-01", "day")
		for _, p := range r.Periods {
			sum += p.Consumption
		}
		if sum.String() != "100.000" {
			t.Errorf("days of January add up to %v, the month is 100.000", sum)
		}
	})
}

func TestDevices_ConsumptionErrors(t *testing.T) {
	w := newDevicesWorld(t, time.UTC)
	ctx := t.Context()
	a := w.approve(t, w.pending(t, "A"), "alice", "0")
	p := w.pending(t, "P")

	for _, tt := range []struct{ name, from, to, g string }{
		{"bad granularity", "2026-10-01", "2026-11-01", "week"},
		{"bad from", "2026-10", "2026-11-01", "day"},
		{"bad to", "2026-10-01", "", "day"},
		{"from = to", "2026-10-01", "2026-10-01", "month"},
		{"367 days", "2026-01-01", "2027-01-03", "day"},
	} {
		if _, err := w.s.Consumption(ctx, a.ID, nil, tt.from, tt.to, tt.g); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", tt.name, err)
		}
	}
	if _, err := w.s.Consumption(ctx, a.ID, &w.bob, "2026-10-01", "2026-11-01", "day"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bob's report on alice's device: err = %v, want ErrNotFound", err)
	}
	r, err := w.s.Consumption(ctx, p, nil, "2026-10-01", "2026-10-04", "day")
	if err != nil || r.Unit != "" || len(r.Periods) != 3 {
		t.Fatalf("pending device: %+v, %v", r, err)
	}
	for _, per := range r.Periods {
		if per.Consumption != 0 {
			t.Errorf("a device never approved consumed %v", per.Consumption)
		}
	}
}
