package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

// Tariffs creates and lists tariffs (admin only, spec п. 6.2).
type Tariffs struct {
	repo storage.TariffRepository
}

// NewTariffs wires the service.
func NewTariffs(repo storage.TariffRepository) *Tariffs {
	return &Tariffs{repo: repo}
}

// Create adds the price per unit of a subtype from validFrom (YYYY-MM-DD)
// on. Errors: domain.ErrInvalid for a bad code, price or date;
// domain.ErrBadReference for an unknown subtype; domain.ErrConflict if the
// subtype already has a tariff on that date.
func (s *Tariffs) Create(ctx context.Context, subtypeCode, price, validFrom string) (domain.Tariff, error) {
	if err := domain.ValidateCode(subtypeCode); err != nil {
		return domain.Tariff{}, domain.Invalidf("subtype_code: %v", err)
	}
	p, err := domain.ParsePrice(price)
	if err != nil {
		return domain.Tariff{}, err
	}
	from, err := domain.ParseDay("valid_from", validFrom)
	if err != nil {
		return domain.Tariff{}, err
	}
	t, err := s.repo.Create(ctx, domain.Tariff{SubtypeCode: subtypeCode, Price: p, ValidFrom: from})
	if err != nil {
		return domain.Tariff{}, fmt.Errorf("create tariff %s from %s: %w", subtypeCode, validFrom, err)
	}
	return t, nil
}

// List returns the tariffs of a subtype ("" — of all), by subtype and date.
// An unknown subtype simply has none.
func (s *Tariffs) List(ctx context.Context, subtypeCode string) ([]domain.Tariff, error) {
	list, err := s.repo.List(ctx, subtypeCode)
	if err != nil {
		return nil, fmt.Errorf("list tariffs: %w", err)
	}
	return list, nil
}

// Bills computes monthly bills (spec п. 8.2).
type Bills struct {
	repo  storage.BillingRepository
	users storage.UserRepository
	loc   *time.Location // TIMEZONE: month boundaries
}

// NewBills wires the service; loc is the TIMEZONE of the month boundaries,
// users resolve the admin's owner filter.
func NewBills(repo storage.BillingRepository, users storage.UserRepository, loc *time.Location) *Bills {
	return &Bills{repo: repo, users: users, loc: loc}
}

// Month bills the month "YYYY-MM". A customer (owner set) always gets their
// own devices and ownerLogin is ignored; the admin (owner nil) gets every
// device, or only ownerLogin's when it is given — an unknown login is a
// filter that matches nothing, not an error. Errors: domain.ErrInvalid for
// a bad month or login.
func (s *Bills) Month(ctx context.Context, month string, owner *int64, ownerLogin string) (domain.Bill, error) {
	m, err := domain.ParseMonth(month, s.loc)
	if err != nil {
		return domain.Bill{}, err
	}
	if owner == nil && ownerLogin != "" {
		login, err := domain.NormalizeLogin(ownerLogin)
		if err != nil {
			return domain.Bill{}, domain.Invalidf("owner: %v", err)
		}
		u, err := s.users.ByLogin(ctx, login)
		switch {
		case errors.Is(err, domain.ErrNotFound):
			return domain.BuildBill(m, nil), nil
		case err != nil:
			return domain.Bill{}, fmt.Errorf("bill owner %q: %w", login, err)
		}
		owner = &u.ID
	}
	src, err := s.repo.MonthSources(ctx, owner, m.From, m.To, m.FirstDay)
	if err != nil {
		return domain.Bill{}, fmt.Errorf("bill %s: %w", month, err)
	}
	return domain.BuildBill(m, src), nil
}
