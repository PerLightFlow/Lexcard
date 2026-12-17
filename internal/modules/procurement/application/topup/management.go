package topup

import (
	"context"
	"errors"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/modules/procurement/domain"
	"github.com/shopspring/decimal"
)

type Management struct{ Watcher *Watcher }
type managementStore interface {
	Control(uint) (domain.TopupControl, error)
	SaveControl(domain.TopupControl) (bool, error)
	TopupRows(uint, string, int, int, func([]domain.Order)) ([]domain.Order, int64, error)
}
type totals struct {
	Credits, Exceptions int
	USD, Fees, Gross    decimal.Decimal
}

func (m *Management) Dashboard(no string, page, size int) (map[string]any, error) {
	w := m.Watcher
	store, ok := w.Store.(managementStore)
	if !ok {
		return nil, errors.New("store unavailable")
	}
	c, err := store.Control(w.ConnectionID)
	if err != nil {
		return nil, err
	}
	zone := time.FixedZone("CST", 8*3600)
	now := time.Now().In(zone)
	starts := []time.Time{time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, zone), time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, zone), {}}
	stats := make([]totals, len(starts))
	rows, total, err := store.TopupRows(w.ConnectionID, no, page, size, func(rows []domain.Order) {
		for _, p := range rows {
			for i, start := range starts {
				t := &stats[i]
				if p.TopupCreditedAt != nil && !p.TopupCreditedAt.Before(start) {
					t.Credits++
					t.USD = t.USD.Add(decimal.NewFromInt(p.TopupPlannedMinor).Shift(-2))
				}
				if p.FundingCompletedAt != nil && !p.FundingCompletedAt.Before(start) {
					fee, _ := decimal.NewFromString(p.FundingFee)
					gross, _ := decimal.NewFromString(p.FundingGross)
					t.Fees = t.Fees.Add(fee)
					t.Gross = t.Gross.Add(gross)
				}
				if !p.TopupStartedAt.Before(start) && p.TopupCreditedAt == nil && (p.Status == constants.ProcurementStatusRejected || p.Status == constants.ProcurementStatusFailed || p.Status == constants.ProcurementStatusCanceled || p.FundingStatus == "unknown" || p.FundingStatus == "failed" || p.FundingStatus == "blocked") {
					t.Exceptions++
				}
			}
		}
	})
	ready := w.ConnectionID != 0 && w.Preview != nil && w.Queue != nil
	return map[string]any{"control": c, "configured": ready, "funding": ready && w.Funding != nil, "rows": rows, "total": total, "stats": stats}, err
}
func (m *Management) UpdateControl(c domain.TopupControl) (bool, error) {
	w := m.Watcher
	store, ok := w.Store.(managementStore)
	if !ok || c.ConnectionID == 0 || c.ConnectionID != w.ConnectionID || w.Preview == nil || w.Queue == nil || (!c.WithdrawalPaused && w.Funding == nil) {
		return false, nil
	}
	return store.SaveControl(c)
}
func (m *Management) Overview(parent context.Context) map[string]any {
	ctx, cancel := context.WithTimeout(parent, 14*time.Second)
	defer cancel()
	w := m.Watcher
	out := map[string]any{"connection": w.ConnectionID}
	if w.ConnectionID == 0 {
		return out
	}
	ch := make(chan map[string]string, 1)
	go func() {
		if client, ok := w.Funding.(interface {
			Overview(context.Context) (map[string]string, error)
		}); ok {
			if v, e := client.Overview(ctx); e == nil && v["spot_free"] != "" {
				ch <- v
				return
			}
		}
		ch <- nil
	}()
	if c, e := w.Connections.Open(w.ConnectionID); e == nil && c != nil {
		if _, balance, valid := readWallet(ctx, c); valid {
			out["usd"] = decimal.NewFromInt(balance).Shift(-2).StringFixed(2)
		}
	}
	out["exchange"] = <-ch
	return out
}
