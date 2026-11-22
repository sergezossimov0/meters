package memory

import (
	"testing"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"

	"github.com/sergezossimov0/meters/internal/storage"
	"github.com/sergezossimov0/meters/internal/storage/storagetest"
)

func TestUsers(t *testing.T) {
	storagetest.UserRepository(t, func(*testing.T) storage.UserRepository { return NewUsers() })
}

func TestMeterTypes(t *testing.T) {
	storagetest.MeterTypeRepository(t, func(*testing.T) storage.MeterTypeRepository { return NewMeterTypes() })
}

func TestGateways(t *testing.T) {
	storagetest.GatewayRepository(t, func(*testing.T) storage.GatewayRepository { return NewGateways() })
}

type readingsFixture struct {
	r      *Readings
	nextGW int64
}

func (f *readingsFixture) NewGateway(*testing.T) int64 { f.nextGW++; return f.nextGW }

func (f *readingsFixture) SetDevice(t *testing.T, serial string, status domain.DeviceStatus, initial domain.Value) {
	t.Helper()
	if err := f.r.SetDevice(serial, status, initial); err != nil {
		t.Fatalf("SetDevice(%s): %v", serial, err)
	}
}

func (f *readingsFixture) Device(_ *testing.T, serial string) (domain.Device, bool) {
	return f.r.Device(serial)
}

func (f *readingsFixture) StoredReadings(_ *testing.T, serial string) []domain.Reading {
	return f.r.StoredReadings(serial)
}

func (f *readingsFixture) State(_ *testing.T, serial string) (domain.DeviceStateRecord, bool) {
	return f.r.State(serial)
}

func (f *readingsFixture) Anomalies(_ *testing.T, serial string) []domain.Anomaly {
	return f.r.DeviceAnomalies(serial)
}

func (f *readingsFixture) OpenAnomaly(t *testing.T, serial string, code domain.AnomalyCode, startedAt time.Time) {
	t.Helper()
	if err := f.r.OpenAnomaly(serial, code, startedAt); err != nil {
		t.Fatalf("OpenAnomaly(%s): %v", serial, err)
	}
}

func TestReadings(t *testing.T) {
	storagetest.ReadingRepository(t, func(*testing.T) (storage.ReadingRepository, storagetest.IngestFixture) {
		r := NewReadings()
		return r, &readingsFixture{r: r}
	})
}

func TestGateways_Heartbeats(t *testing.T) {
	storagetest.HeartbeatRules(t, func(*testing.T) storage.GatewayRepository { return NewGateways() })
}

func TestOverview(t *testing.T) {
	storagetest.OverviewRepository(t, func(*testing.T) storagetest.OverviewStores {
		g, r := NewGateways(), NewReadings()
		return storagetest.OverviewStores{Gateways: g, Readings: r, Overview: NewOverview(g, r), Fixture: &readingsFixture{r: r}}
	})
}

func deviceStores(*testing.T) storagetest.DeviceStores {
	r, users, types := NewReadings(), NewUsers(), NewMeterTypes()
	tariffs := NewTariffs(types)
	return storagetest.DeviceStores{Devices: NewDevices(r, users, types), Readings: r, Users: users,
		MeterTypes: types, Anomalies: NewAnomalies(r), Tariffs: tariffs, Billing: NewBilling(r, tariffs),
		Fixture: &readingsFixture{r: r}}
}

func TestDevices(t *testing.T) { storagetest.DeviceRepository(t, deviceStores) }

func TestAnomalies(t *testing.T) { storagetest.AnomalyRepository(t, deviceStores) }

func TestTariffs(t *testing.T) { storagetest.TariffRepository(t, deviceStores) }

func TestBilling(t *testing.T) { storagetest.BillingRepository(t, deviceStores) }
