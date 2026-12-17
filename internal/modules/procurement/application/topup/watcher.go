package topup

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	pc "github.com/dujiao-next/internal/modules/procurement/contract"
	"github.com/dujiao-next/internal/modules/procurement/domain"
	"github.com/shopspring/decimal"
)

type Watcher struct {
	Funding      pc.FundingGateway
	Alert        func(*domain.Order, string)
	Preview      pc.TopupPreviewer
	ConnectionID uint
	Store        pc.Repository
	Orders       pc.OrderRepository
	SKUs         pc.SKUMappingReader
	Connections  pc.ConnectionProvider
	Queue        pc.Enqueuer
	Lifecycle    pc.OrderLifecycle
	Reject       func(*domain.Order, string)
}

const topupWait = 15 * time.Minute
const topupPoll = 15 * time.Second

var usdPattern = regexp.MustCompile(`^[0-9]{1,12}(\.[0-9]{1,2})?$`)

func usdMinor(raw string) (int64, bool) {
	if !usdPattern.MatchString(raw) {
		return 0, false
	}
	value, err := decimal.NewFromString(raw)
	if err != nil {
		return 0, false
	}
	return value.Shift(2).IntPart(), true
}

type walletReader interface {
	ProcurementWallet(context.Context) (uint, string, string, error)
}
type topupStore interface {
	BeginTopup(*domain.Order) (bool, error)
	ChangeFunding(*domain.Order, map[string]any) (bool, error)
	ClaimQuote(uint) (bool, error)
	ResumeAfterTopup(*domain.Order) (bool, error)
}
type syncedPriceReader interface{ TopupUnitPrice(uint, uint) string }

func readWallet(ctx context.Context, c pc.UpstreamConnection) (uint, int64, bool) {
	reader, ok := c.(walletReader)
	if !ok {
		return 0, 0, false
	}
	id, raw, currency, err := reader.ProcurementWallet(ctx)
	amount, valid := usdMinor(raw)
	return id, amount, valid && id != 0 && currency == "USD" && err == nil
}

// A generic payment failure is ambiguous. Never trust the cancel flag in the
// failed POST: the upstream may have failed to cancel the order.
func canceledCost(ctx context.Context, c pc.UpstreamConnection, id uint) (int64, bool) {
	detail, err := c.GetOrder(ctx, id)
	if err != nil || detail == nil || detail.OrderID != id || detail.Currency != "USD" || strings.ToLower(detail.Status) != "canceled" || detail.Fulfillment != nil || len(detail.RefundRecords) > 0 {
		return 0, false
	}
	if detail.RefundedAmount != "" {
		refunded, ok := usdMinor(detail.RefundedAmount)
		if !ok || refunded != 0 {
			return 0, false
		}
	}
	return usdMinor(detail.Amount)
}

func (s *Watcher) Start(p *domain.Order, local *domain.LocalOrder, c pc.UpstreamConnection, r *pc.CreateOrderResult, sku uint) (bool, error) {
	if s.ConnectionID == 0 || p.ConnectionID != s.ConnectionID || p.TopupStartedAt != nil || s.Queue == nil {
		return false, nil
	}
	store, ok := s.Store.(topupStore)
	if !ok || len(local.Items) != 1 || local.RefundedAmount.IsPositive() || p.UpstreamOrderID != 0 {
		return false, nil
	}
	code := strings.ToLower(strings.TrimSpace(r.ErrorCode))
	if code != "insufficient_balance" && code != "payment_failed" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var cost int64
	if r.OrderID != 0 {
		var canceled bool
		cost, canceled = canceledCost(ctx, c, r.OrderID)
		if !canceled {
			return false, nil
		}
	} else if code == "insufficient_balance" {
		item := local.Items[0]
		prices, found := s.SKUs.(syncedPriceReader)
		if !found || item.Quantity < 1 {
			return false, nil
		}
		unit, valid := usdMinor(prices.TopupUnitPrice(item.SKUID, sku))
		if !valid || unit <= 0 || int64(item.Quantity) > (1<<63-1)/unit {
			return false, nil
		}
		cost = unit * int64(item.Quantity)
	}
	if cost <= 0 {
		return false, nil
	}
	wallet, balance, valid := readWallet(ctx, c)
	if !valid || balance >= cost {
		return false, nil
	}
	now := time.Now()
	p.TopupStartedAt = &now
	p.TopupFailedOrderID = r.OrderID
	p.TopupWalletID = wallet
	p.TopupCostMinor = cost
	p.TopupBalanceMinor = balance
	p.TopupPlannedMinor = max(cost-balance, 500)
	claimed, err := store.BeginTopup(p)
	if !claimed && err == nil {
		if controls, ok := store.(interface {
			Control(uint) (domain.TopupControl, error)
		}); ok {
			c, e := controls.Control(p.ConnectionID)
			if e != nil {
				return true, e
			}
			if c.TopupPaused {
				p.TopupStartedAt = nil
				return false, nil
			}
		}
	}
	if err != nil || !claimed {
		return true, err
	}
	if local.ParentID != nil && s.Lifecycle != nil {
		if _, err := s.Lifecycle.SyncParentStatus(*local.ParentID, now); err != nil {
			logger.Warnw("topup_parent_sync_failed", "procurement_order_id", p.ID, "error", err)
		}
	}
	logger.Infow("procurement_topup_preview", "procurement_order_id", p.ID, "usd_minor", p.TopupPlannedMinor)
	return true, s.Queue.EnqueuePoll(p.ID, topupPoll)
}

// Only an observed balance on the original supplier account can resume a
// purchase. Exchange completion alone never acts as a supplier credit.
func (s *Watcher) Poll(p *domain.Order) error {
	if s.Queue == nil {
		return fmt.Errorf("missing procurement queue")
	}
	// A withdrawal already in flight must be reconciled even after a refund or timeout.
	switch p.FundingStatus {
	case "submitting", "processing", "unknown":
		if s.Funding != nil && p.TopupQuoteExpiresAt != nil {
			if err := s.fund(p, "status"); err != nil {
				return err
			}
		}
		if p.TopupStartedAt == nil || time.Since(*p.TopupStartedAt) >= topupWait {
			return s.Queue.EnqueuePoll(p.ID, time.Minute)
		}
		return s.Queue.EnqueuePoll(p.ID, topupPoll)
	}
	local, err := s.Orders.GetByID(p.LocalOrderID)
	if err != nil {
		return err
	}
	if local == nil || local.RefundedAmount.IsPositive() || (local.Status != constants.OrderStatusPaid && local.Status != constants.OrderStatusFulfilling) {
		_, err := s.Store.UpdateStatus(p.ID, p.Status, constants.ProcurementStatusCanceled, nil)
		return err
	}
	if p.FundingStatus == "blocked" || p.FundingStatus == "failed" {
		s.Reject(p, "withdrawal "+p.FundingStatus+" "+p.FundingReason)
		return nil
	}
	if p.TopupStartedAt == nil || time.Since(*p.TopupStartedAt) >= topupWait || p.ConnectionID != s.ConnectionID || p.TopupCostMinor <= 0 {
		s.Reject(p, "topup wait expired or disabled")
		return nil
	}
	c, err := s.Connections.Open(p.ConnectionID)
	if err != nil || c == nil {
		return s.Queue.EnqueuePoll(p.ID, topupPoll)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	wallet, balance, valid := readWallet(ctx, c)
	if !valid || wallet != p.TopupWalletID {
		return s.Queue.EnqueuePoll(p.ID, topupPoll)
	}
	if p.TopupFailedOrderID != 0 {
		cost, ok := canceledCost(ctx, c, p.TopupFailedOrderID)
		if !ok || cost != p.TopupCostMinor {
			return s.Queue.EnqueuePoll(p.ID, topupPoll)
		}
	}
	if balance < p.TopupCostMinor {
		if balance == p.TopupBalanceMinor && p.TopupQuoteRequested && s.Funding != nil && p.TopupProviderID != "" && p.FundingStatus == "" && p.TopupQuoteExpiresAt != nil {
			if err := s.fund(p, "submit"); err != nil {
				return err
			}
		}
		if s.Preview != nil && !p.TopupQuoteRequested && balance == p.TopupBalanceMinor {
			if err := s.requestQuote(p); err != nil {
				return err
			}
		}
		return s.Queue.EnqueuePoll(p.ID, topupPoll)
	}
	// A different order may have funded this wallet. Correlate the exact checkout
	// before resuming, even if the quote response was lost after opening it.
	if p.TopupQuoteRequested {
		if s.Preview == nil {
			return s.Queue.EnqueuePoll(p.ID, topupPoll)
		}
		credit, err := s.Preview.Credit(ctx, pc.CreditCheck{ID: p.TopupProviderID, TopupPreviewRequest: previewRequest(p)})
		if err != nil || credit.ID == "" || credit.Status != "CREDITED" || (p.TopupProviderID != "" && credit.ID != p.TopupProviderID) {
			return s.Queue.EnqueuePoll(p.ID, topupPoll)
		}
		p.TopupProviderID = credit.ID
	}
	store, ok := s.Store.(topupStore)
	if !ok {
		return fmt.Errorf("missing topup store")
	}
	won, err := store.ResumeAfterTopup(p)
	if !won || err != nil {
		return err
	}
	return s.Queue.EnqueueSubmit(p.ID, 0)
}

func (s *Watcher) Requeue() {
	if s.Queue == nil {
		return
	}
	for page := 1; ; page++ {
		rows, total, err := s.Store.List(pc.ListFilter{Status: constants.ProcurementStatusWaitingTopup, Page: page, PageSize: 100})
		if err != nil {
			return
		}
		for _, p := range rows {
			if time.Since(p.UpdatedAt) >= 5*time.Minute {
				if err := s.Queue.EnqueuePoll(p.ID, 0); err != nil {
					logger.Warnw("topup_requeue_failed", "procurement_order_id", p.ID, "error", err)
				}
			}
		}
		if len(rows) == 0 || int64(page*100) >= total {
			return
		}
	}
}

var addressPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
var amountPattern = regexp.MustCompile(`^[0-9]{1,12}(\.[0-9]{1,8})?$`)

func validQuote(q pc.TopupQuote, now time.Time) bool {
	if q.ID == "" || len(q.ID) > 100 || q.Network != "BEP20" || q.Asset != "USDT" || !q.ExpiresAt.After(now) {
		return false
	}
	if !addressPattern.MatchString(q.Address) || strings.Trim(q.Address[2:], "0") == "" || !amountPattern.MatchString(q.Amount) {
		return false
	}
	amount, err := decimal.NewFromString(q.Amount)
	return err == nil && amount.IsPositive()
}

func (s *Watcher) requestQuote(p *domain.Order) error {
	store, ok := s.Store.(topupStore)
	if !ok {
		return fmt.Errorf("missing quote store")
	}
	claimed, err := store.ClaimQuote(p.ID)
	if err != nil || !claimed {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	quote, err := s.Preview.Preview(ctx, previewRequest(p))
	if err != nil || !validQuote(quote, time.Now()) {
		logger.Warnw("procurement_quote_unavailable", "procurement_order_id", p.ID)
		if s.Alert != nil {
			s.Alert(p, "Top-up checkout unavailable; no withdrawal submitted")
		}
		return nil
	}
	_, err = s.Store.UpdateStatus(p.ID, p.Status, p.Status, map[string]any{
		"topup_provider_id": quote.ID, "topup_quote_amount": quote.Amount, "topup_quote_address": quote.Address, "topup_quote_expires_at": quote.ExpiresAt,
	})
	return err
}

func previewRequest(p *domain.Order) pc.TopupPreviewRequest {
	return pc.TopupPreviewRequest{
		TraceID: p.TraceID, ConnectionID: p.ConnectionID, WalletID: p.TopupWalletID, Balance: p.TopupBalanceMinor, Minor: p.TopupPlannedMinor,
	}
}

var reasonPattern = regexp.MustCompile(`^[a-z_]{1,40}$`)

var withdrawalPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)
var txPattern = regexp.MustCompile(`^0x[a-fA-F0-9]{64}$`)

func (s *Watcher) fund(p *domain.Order, action string) error {
	store, ok := s.Store.(topupStore)
	if !ok {
		return fmt.Errorf("missing funding store")
	}
	req := pc.FundingRequest{
		Action: action, TraceID: p.TraceID, ConnectionID: p.ConnectionID, WalletID: p.TopupWalletID, Minor: p.TopupPlannedMinor,
		TopupQuote: pc.TopupQuote{ID: p.TopupProviderID, Asset: "USDT", Network: "BEP20", Amount: p.TopupQuoteAmount, Address: p.TopupQuoteAddress, ExpiresAt: *p.TopupQuoteExpiresAt},
	}
	if action == "submit" {
		if !validQuote(req.TopupQuote, time.Now()) || p.TopupPlannedMinor != max(500, p.TopupCostMinor-p.TopupBalanceMinor) {
			return nil
		}
		won, err := store.ChangeFunding(p, map[string]any{"funding_status": "submitting"})
		if err != nil || !won {
			return err
		}
		p.FundingStatus = "submitting"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	result, err := s.Funding.Fund(ctx, req)
	if err != nil || !validFunding(req, result) || (p.FundingID != "" && p.FundingID != result.WithdrawalID) ||
		(p.FundingGross != "" && (p.FundingGross != result.Gross || p.FundingFee != result.Fee)) {
		result = pc.FundingResult{Status: "unknown", Reason: "unverified_response"}
	}
	updates := map[string]any{"funding_status": result.Status, "funding_reason": result.Reason}
	if result.Status == "completed" {
		updates["funding_completed_at"] = time.Now()
	}
	if result.WithdrawalID != "" {
		updates["funding_id"] = result.WithdrawalID
	}
	if result.TxID != "" {
		updates["funding_tx_id"] = result.TxID
	}
	if result.Gross != "" {
		updates["funding_gross"] = result.Gross
		updates["funding_fee"] = result.Fee
	}
	saved, err := store.ChangeFunding(p, updates)
	if err == nil && saved && result.Status == "unknown" && p.FundingStatus != "unknown" && s.Alert != nil {
		s.Alert(p, "Binance withdrawal uncertain. Reconcile original order only.")
	}
	return err
}

func validFunding(req pc.FundingRequest, r pc.FundingResult) bool {
	if r.Status == "blocked" {
		return req.Action == "submit" && reasonPattern.MatchString(r.Reason) && r.Fee == "" && r.Gross == "" && r.WithdrawalID == "" && r.TxID == ""
	}
	if r.Status != "processing" && r.Status != "completed" && r.Status != "failed" && r.Status != "unknown" {
		return false
	}
	if r.Reason != "" || !validQuote(req.TopupQuote, time.Time{}) || !amountPattern.MatchString(r.Fee) || !amountPattern.MatchString(r.Gross) {
		return false
	}
	if (r.WithdrawalID != "" || r.Status == "completed" || r.Status == "processing") && !withdrawalPattern.MatchString(r.WithdrawalID) {
		return false
	}
	if r.Status == "completed" {
		if !txPattern.MatchString(r.TxID) {
			return false
		}
	} else if r.TxID != "" {
		return false
	}
	net, _ := decimal.NewFromString(req.Amount)
	fee, _ := decimal.NewFromString(r.Fee)
	gross, _ := decimal.NewFromString(r.Gross)
	return net.Add(fee).Equal(gross)
}
