package storagetest

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

// DeviceStores are the repositories DeviceRepository works with, sharing
// one storage: devices appear through Readings, owners come from Users,
// subtypes from MeterTypes.
type DeviceStores struct {
	Devices    storage.DeviceRepository
	Readings   storage.ReadingRepository
	Users      storage.UserRepository
	MeterTypes storage.MeterTypeRepository
	Anomalies  storage.AnomalyRepository // for AnomalyRepository; may be nil for DeviceRepository
	Tariffs    storage.TariffRepository  // for TariffRepository and BillingRepository; may be nil otherwise
	Billing    storage.BillingRepository // for BillingRepository; may be nil otherwise
	Fixture    IngestFixture             // gateways and device lookup by serial
}

// deviceWorld is a prepared storage: a gateway, a subtype test_water (m3),
// customers alice and bob, admin root.
type deviceWorld struct {
	DeviceStores
	gw               int64
	alice, bob, root domain.User
}

func newDeviceWorld(t *testing.T, newStores func(t *testing.T) DeviceStores) deviceWorld {
	t.Helper()
	s := newStores(t)
	w := deviceWorld{DeviceStores: s, gw: s.Fixture.NewGateway(t)}
	mustType(t, s.MeterTypes, "testtype", "Test type")
	mustSubtype(t, s.MeterTypes, "testtype", "test_water", "Test water", "m3")
	user := func(login string, role domain.Role) domain.User {
		u, err := s.Users.Create(t.Context(), domain.User{Login: login, PasswordHash: "x", Role: role})
		if err != nil {
			t.Fatalf("create user %s: %v", login, err)
		}
		return u
	}
	w.alice, w.bob, w.root = user("alice", domain.RoleCustomer), user("bob", domain.RoleCustomer), user("root", domain.RoleAdmin)
	return w
}

// pending creates a pending device through a status-only batch.
func (w deviceWorld) pending(t *testing.T, serial string) int64 {
	t.Helper()
	ingest(t, w.Readings, w.gw, "create-"+serial, statusOnly(serial))
	d, ok := w.Fixture.Device(t, serial)
	if !ok {
		t.Fatalf("device %s is not created", serial)
	}
	return d.ID
}

func approval(owner, initial string) domain.Approval {
	a, err := domain.NewApproval("test_water", owner, "ул. Абая 1, кв. 5", initial)
	if err != nil {
		panic(err)
	}
	return a
}

// approved creates a device and approves it for owner.
func (w deviceWorld) approved(t *testing.T, serial, owner, initial string) domain.Device {
	t.Helper()
	d, err := w.Devices.Approve(t.Context(), w.pending(t, serial), approval(owner, initial))
	if err != nil {
		t.Fatalf("Approve(%s): %v", serial, err)
	}
	return d
}

func ids(ds []domain.Device) []int64 {
	out := []int64{}
	for _, d := range ds {
		out = append(out, d.ID)
	}
	return out
}

func values(vs []*domain.Value) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		if v == nil {
			out[i] = "nil"
		} else {
			out[i] = v.String()
		}
	}
	return out
}

// DeviceRepository checks a storage.DeviceRepository. newStores must return
// empty repositories over one storage.
func DeviceRepository(t *testing.T, newStores func(t *testing.T) DeviceStores) {
	t.Run("approve fills the device", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		id := w.pending(t, "A")
		before := time.Now()
		got, err := w.Devices.Approve(t.Context(), id, approval("alice", "1234.5"))
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != id || got.Serial != "A" || got.Model != "WM-X1" || got.Status != domain.DeviceActive ||
			got.SubtypeID == nil || got.SubtypeCode != "test_water" || got.Unit != "m3" ||
			got.OwnerID == nil || *got.OwnerID != w.alice.ID || got.OwnerLogin != "alice" ||
			got.Address != "ул. Абая 1, кв. 5" || got.InitialValue == nil || *got.InitialValue != 1234500 ||
			got.GatewayID != w.gw || got.ActivatedAt == nil {
			t.Fatalf("approved device %+v", got)
		}
		if d := got.ActivatedAt.Sub(before); d < -time.Minute || d > time.Minute {
			t.Errorf("activated_at %v, want about now", got.ActivatedAt)
		}
		again, err := w.Devices.ByID(t.Context(), id, nil)
		if err != nil || again.Status != domain.DeviceActive || again.OwnerLogin != "alice" ||
			again.SubtypeCode != "test_water" || !again.ActivatedAt.Equal(*got.ActivatedAt) {
			t.Errorf("ByID after approve = %+v, %v", again, err)
		}
	})

	t.Run("approve errors leave the device pending", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		id := w.pending(t, "A")
		bad := func(sub, owner string) domain.Approval {
			a := approval("alice", "0")
			a.SubtypeCode, a.OwnerLogin = sub, owner
			return a
		}
		tests := []struct {
			name string
			id   int64
			a    domain.Approval
			want error
			text string
		}{
			{"unknown device", id + 100, bad("nosuch", "nobody"), domain.ErrNotFound, ""},
			{"unknown subtype", id, bad("nosuch", "alice"), domain.ErrBadReference, "subtype_code"},
			{"unknown owner", id, bad("test_water", "nobody"), domain.ErrBadReference, "owner_login"},
			{"owner is an admin", id, bad("test_water", "root"), domain.ErrBadReference, "owner_login"},
		}
		for _, tt := range tests {
			_, err := w.Devices.Approve(t.Context(), tt.id, tt.a)
			if !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.text) {
				t.Errorf("%s: err = %v, want %v about %q", tt.name, err, tt.want, tt.text)
			}
		}
		d, err := w.Devices.ByID(t.Context(), id, nil)
		if err != nil || d.Status != domain.DevicePending || d.OwnerID != nil || d.InitialValue != nil || d.ActivatedAt != nil {
			t.Errorf("after failed approvals: %+v, %v; want untouched pending", d, err)
		}
	})

	t.Run("approve of a non-pending device", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		d := w.approved(t, "A", "alice", "0")
		// The status is checked before the references.
		for _, a := range []domain.Approval{approval("bob", "5"), {SubtypeCode: "nosuch", OwnerLogin: "nobody"}} {
			if _, err := w.Devices.Approve(t.Context(), d.ID, a); !errors.Is(err, domain.ErrWrongStatus) {
				t.Errorf("approve of an active device: err = %v, want ErrWrongStatus", err)
			}
		}
		if got, _ := w.Devices.ByID(t.Context(), d.ID, nil); got.OwnerLogin != "alice" || *got.InitialValue != 0 {
			t.Errorf("the second approval changed the device: %+v", got)
		}
	})

	t.Run("parallel approve and reject: exactly one wins", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		id := w.pending(t, "A")
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			wins []string
		)
		for i := range 8 {
			wg.Go(func() {
				var err error
				name := "reject"
				if i%2 == 0 {
					name = "approve"
					_, err = w.Devices.Approve(t.Context(), id, approval("alice", "0"))
				} else {
					_, err = w.Devices.SetStatus(t.Context(), id, domain.DevicePending, domain.DeviceRejected)
				}
				switch {
				case err == nil:
					mu.Lock()
					wins = append(wins, name)
					mu.Unlock()
				case !errors.Is(err, domain.ErrWrongStatus):
					t.Errorf("%s: err = %v, want ErrWrongStatus for the losers", name, err)
				}
			})
		}
		wg.Wait()
		if len(wins) != 1 {
			t.Fatalf("winners %v, want exactly one", wins)
		}
		d, _ := w.Devices.ByID(t.Context(), id, nil)
		if want := map[string]domain.DeviceStatus{"approve": domain.DeviceActive, "reject": domain.DeviceRejected}[wins[0]]; d.Status != want {
			t.Errorf("status %s after %s won", d.Status, wins[0])
		}
	})

	t.Run("set status", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		d := w.approved(t, "A", "alice", "0")
		got, err := w.Devices.SetStatus(t.Context(), d.ID, domain.DeviceActive, domain.DeviceBlocked)
		if err != nil || got.Status != domain.DeviceBlocked || got.OwnerLogin != "alice" {
			t.Fatalf("block = %+v, %v", got, err)
		}
		if _, err := w.Devices.SetStatus(t.Context(), d.ID, domain.DeviceActive, domain.DeviceBlocked); !errors.Is(err, domain.ErrWrongStatus) {
			t.Errorf("from a status the device is not in: err = %v, want ErrWrongStatus", err)
		}
		if _, err := w.Devices.SetStatus(t.Context(), d.ID+100, domain.DeviceActive, domain.DeviceBlocked); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("unknown device: err = %v, want ErrNotFound", err)
		}
		got, err = w.Devices.SetStatus(t.Context(), d.ID, domain.DeviceBlocked, domain.DeviceActive)
		if err != nil || got.Status != domain.DeviceActive || !got.ActivatedAt.Equal(*d.ActivatedAt) {
			t.Errorf("unblock = %+v, %v; want active with the same activated_at", got, err)
		}
	})

	t.Run("owners see only their devices", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		a := w.approved(t, "A", "alice", "0")
		p := w.pending(t, "P")
		for _, tt := range []struct {
			name  string
			id    int64
			owner *int64
			found bool
		}{
			{"own", a.ID, &w.alice.ID, true},
			{"foreign", a.ID, &w.bob.ID, false},
			{"admin (no owner filter)", a.ID, nil, true},
			{"pending, by a customer", p, &w.alice.ID, false},
			{"pending, by admin", p, nil, true},
			{"unknown", a.ID + 100, nil, false},
		} {
			_, err := w.Devices.ByID(t.Context(), tt.id, tt.owner)
			if tt.found != (err == nil) || (!tt.found && !errors.Is(err, domain.ErrNotFound)) {
				t.Errorf("%s: err = %v, want found=%v", tt.name, err, tt.found)
			}
		}
	})

	t.Run("list with filters", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		all, err := w.Devices.List(t.Context(), storage.DeviceFilter{})
		if err != nil || all == nil || len(all) != 0 {
			t.Fatalf("empty list = %v, %v; want empty non-nil", all, err)
		}
		a1 := w.approved(t, "A1", "alice", "0")
		p := w.pending(t, "P")
		b := w.approved(t, "B", "bob", "0")
		a2 := w.approved(t, "A2", "alice", "0")
		if _, err := w.Devices.SetStatus(t.Context(), a2.ID, domain.DeviceActive, domain.DeviceBlocked); err != nil {
			t.Fatal(err)
		}
		active, blocked := domain.DeviceActive, domain.DeviceBlocked
		for _, tt := range []struct {
			name string
			f    storage.DeviceFilter
			want []int64
		}{
			{"all", storage.DeviceFilter{}, []int64{a1.ID, p, b.ID, a2.ID}},
			{"alice", storage.DeviceFilter{OwnerID: &w.alice.ID}, []int64{a1.ID, a2.ID}},
			{"active", storage.DeviceFilter{Status: active}, []int64{a1.ID, b.ID}},
			{"alice, blocked", storage.DeviceFilter{OwnerID: &w.alice.ID, Status: blocked}, []int64{a2.ID}},
			{"root owns nothing", storage.DeviceFilter{OwnerID: &w.root.ID}, []int64{}},
		} {
			got, err := w.Devices.List(t.Context(), tt.f)
			if err != nil || !slices.Equal(ids(got), tt.want) {
				t.Errorf("%s: %v, %v; want %v", tt.name, ids(got), err, tt.want)
			}
		}
		list, _ := w.Devices.List(t.Context(), storage.DeviceFilter{})
		if pd := list[1]; pd.Status != domain.DevicePending || pd.SubtypeCode != "" || pd.OwnerLogin != "" ||
			pd.InitialValue != nil || pd.ActivatedAt != nil {
			t.Errorf("pending device in the list: %+v", pd)
		}
		if ad := list[0]; ad.SubtypeCode != "test_water" || ad.Unit != "m3" || ad.OwnerLogin != "alice" {
			t.Errorf("approved device in the list: %+v", ad)
		}
	})

	t.Run("approved device takes readings; readings by period", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		d := w.approved(t, "A", "alice", "5")
		other := w.approved(t, "B", "bob", "0")
		res := ingest(t, w.Readings, w.gw, "r1",
			dev("A", in(0, "10"), in(1, "20"), in(2, "15"), in(3, "30")),
			dev("B", in(1, "99")))
		wantResult(t, res, 5, 0)

		got, err := w.Devices.Readings(t.Context(), d.ID, hr(1), hr(3))
		want := []domain.Reading{rd(1, "20", false), rd(2, "15", true)}
		if err != nil || !slices.EqualFunc(got, want, func(a, b domain.Reading) bool {
			return a.MeasuredAt.Equal(b.MeasuredAt) && a.Value == b.Value && a.IsDecrease == b.IsDecrease
		}) {
			t.Errorf("Readings [1h, 3h) = %v, %v; want %v", got, err, want)
		}
		if got, err := w.Devices.Readings(t.Context(), d.ID, hr(10), hr(20)); err != nil || got == nil || len(got) != 0 {
			t.Errorf("no readings in the period: %v, %v; want empty non-nil", got, err)
		}
		if got, _ := w.Devices.Readings(t.Context(), other.ID, hr(0), hr(10)); len(got) != 1 {
			t.Errorf("readings of B: %v; want only its own", got)
		}
	})

	t.Run("values before moments", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		d := w.approved(t, "A", "alice", "5")
		w.approved(t, "B", "bob", "0")
		ingest(t, w.Readings, w.gw, "r1",
			dev("A", in(0, "10"), in(1, "20"), in(2, "15"), in(3, "30")),
			dev("B", in(0, "1000")))
		ts := []time.Time{hr(0), hr(1), hr(1).Add(time.Microsecond), hr(3), hr(10), hr(-5)}
		got, err := w.Devices.ValuesBefore(t.Context(), d.ID, ts)
		// Strictly before; the flagged 15 at 2h is skipped.
		want := []string{"nil", "10.000", "20.000", "20.000", "30.000", "nil"}
		if err != nil || !slices.Equal(values(got), want) {
			t.Errorf("ValuesBefore = %v, %v; want %v", values(got), err, want)
		}
		if got, err := w.Devices.ValuesBefore(t.Context(), d.ID, nil); err != nil || len(got) != 0 {
			t.Errorf("no moments: %v, %v", got, err)
		}
		if got, _ := w.Devices.ValuesBefore(t.Context(), d.ID+100, ts[:2]); !slices.Equal(values(got), []string{"nil", "nil"}) {
			t.Errorf("unknown device: %v; want nils", values(got))
		}
	})
}
