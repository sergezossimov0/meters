package memory

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

var _ storage.GatewayRepository = (*Gateways)(nil)

// Gateways is an in-memory storage.GatewayRepository.
type Gateways struct {
	mu        sync.RWMutex
	byID      map[int64]domain.Gateway
	byKeyHash map[string]int64
	statuses  map[int64]domain.GatewayStatus
	nextID    int64
}

// NewGateways returns an empty repository.
func NewGateways() *Gateways {
	return &Gateways{
		byID: map[int64]domain.Gateway{}, byKeyHash: map[string]int64{}, statuses: map[int64]domain.GatewayStatus{},
	}
}

// Create implements storage.GatewayRepository.
func (r *Gateways) Create(_ context.Context, g domain.Gateway, keyHash []byte) (domain.Gateway, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, taken := r.byKeyHash[string(keyHash)]; taken {
		return domain.Gateway{}, domain.ErrConflict
	}
	r.nextID++
	g.ID = r.nextID
	g.CreatedAt = time.Now().UTC()
	r.byID[g.ID] = g
	r.byKeyHash[string(keyHash)] = g.ID
	return g, nil
}

// List implements storage.GatewayRepository.
func (r *Gateways) List(_ context.Context) ([]domain.Gateway, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	list := make([]domain.Gateway, 0, len(r.byID))
	for _, id := range slices.Sorted(maps.Keys(r.byID)) {
		list = append(list, r.byID[id])
	}
	return list, nil
}

// ByKeyHash implements storage.GatewayRepository.
func (r *Gateways) ByKeyHash(_ context.Context, keyHash []byte) (domain.Gateway, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.byKeyHash[string(keyHash)]
	if !ok {
		return domain.Gateway{}, domain.ErrNotFound
	}
	return r.byID[id], nil
}

// SetBlocked implements storage.GatewayRepository.
func (r *Gateways) SetBlocked(_ context.Context, id int64, blocked bool) (domain.Gateway, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.byID[id]
	if !ok {
		return domain.Gateway{}, domain.ErrNotFound
	}
	g.Blocked = blocked
	r.byID[id] = g
	return g, nil
}

// ApplyHeartbeat implements storage.GatewayRepository.
func (r *Gateways) ApplyHeartbeat(_ context.Context, id int64, hb domain.Heartbeat) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.byID[id]
	if !ok {
		return false, domain.ErrNotFound
	}
	now := time.Now().UTC()
	g.LastHeartbeatAt = &now
	prev, had := r.statuses[id]
	applied := !had ||
		(prev.Heartbeat.BootID == hb.BootID && hb.Seq > prev.Heartbeat.Seq) ||
		(prev.Heartbeat.BootID != hb.BootID && hb.SentAt.After(prev.Heartbeat.SentAt))
	if applied {
		hb.Host.CPUPct = slices.Clone(hb.Host.CPUPct)
		r.statuses[id] = domain.GatewayStatus{Heartbeat: hb, ReceivedAt: now}
		g.ReportInterval = time.Duration(hb.ReportIntervalS) * time.Second
	}
	r.byID[id] = g
	return applied, nil
}

// Status implements storage.GatewayRepository.
func (r *Gateways) Status(_ context.Context, id int64) (domain.GatewayStatus, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	st, ok := r.statuses[id]
	if !ok {
		return domain.GatewayStatus{}, domain.ErrNotFound
	}
	st.Heartbeat.Host.CPUPct = slices.Clone(st.Heartbeat.Host.CPUPct)
	return st, nil
}

// overview returns the gateways with their snapshots, for Overview.
func (r *Gateways) overview() []domain.GatewayOverview {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]domain.GatewayOverview, 0, len(r.byID))
	for _, id := range slices.Sorted(maps.Keys(r.byID)) {
		o := domain.GatewayOverview{Gateway: r.byID[id]}
		if st, ok := r.statuses[id]; ok {
			st.Heartbeat.Host.CPUPct = slices.Clone(st.Heartbeat.Host.CPUPct)
			o.Status = &st
		}
		out = append(out, o)
	}
	return out
}
