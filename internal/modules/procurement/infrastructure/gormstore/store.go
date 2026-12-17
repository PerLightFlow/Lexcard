package gormstore

import (
	"errors"
	"time"

	"github.com/dujiao-next/internal/constants"

	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	procurementcontract "github.com/dujiao-next/internal/modules/procurement/contract"
	procurementdomain "github.com/dujiao-next/internal/modules/procurement/domain"
	"github.com/dujiao-next/internal/modules/procurement/infrastructure/orderreader"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Store struct {
	db *gorm.DB
}

var _ procurementcontract.Repository = (*Store)(nil)

func New(db *gorm.DB) *Store { return &Store{db: db} }

func (s *Store) GetByID(id uint) (*procurementdomain.Order, error) {
	var order procurementdomain.Order
	if err := preloadProcurement(s.active()).First(&order, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if err := s.attachLocalOrder(&order); err != nil {
		return nil, err
	}
	return &order, nil
}

func (s *Store) GetByLocalOrderID(localOrderID uint) (*procurementdomain.Order, error) {
	return s.first("local_order_id = ?", localOrderID)
}

func (s *Store) GetByLocalOrderNo(localOrderNo string) (*procurementdomain.Order, error) {
	return s.first("local_order_no = ?", localOrderNo)
}

func (s *Store) first(query string, argument any) (*procurementdomain.Order, error) {
	var order procurementdomain.Order
	if err := preloadProcurement(s.active().Where(query, argument)).First(&order).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if err := s.attachLocalOrder(&order); err != nil {
		return nil, err
	}
	return &order, nil
}

func (s *Store) Create(order *procurementdomain.Order) error {
	return s.db.Omit(clause.Associations).Create(order).Error
}

func (s *Store) UpdateStatus(id uint, fromStatus, toStatus string, updates map[string]interface{}) (bool, error) {
	if updates == nil {
		updates = map[string]interface{}{}
	}
	updates["status"] = toStatus
	query := s.db.Model(&procurementdomain.Order{}).
		Where("id = ? AND deleted_at IS NULL AND status = ?", id, fromStatus)
	if fromStatus == constants.ProcurementStatusWaitingTopup && toStatus != fromStatus {
		query = query.Where("COALESCE(funding_status, '') NOT IN ?", []string{"submitting", "processing", "unknown"})
	}
	result := query.Updates(updates)
	return result.RowsAffected == 1, result.Error
}

func (s *Store) List(filter procurementcontract.ListFilter) ([]procurementdomain.Order, int64, error) {
	query := applyFilter(s.active().Model(&procurementdomain.Order{}), filter)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	query = preloadProcurement(query.Order("created_at DESC"))
	if filter.Page > 0 && filter.PageSize > 0 {
		query = query.Offset((filter.Page - 1) * filter.PageSize).Limit(filter.PageSize)
	}
	var orders []procurementdomain.Order
	if err := query.Find(&orders).Error; err != nil {
		return nil, 0, err
	}
	if err := s.attachLocalOrders(orders); err != nil {
		return nil, 0, err
	}
	return orders, total, nil
}

func (s *Store) StatsByStatus(filter procurementcontract.ListFilter) (map[string]int64, error) {
	filter.Status = ""
	type row struct {
		Status string
		Count  int64
	}
	var rows []row
	query := applyFilter(s.active().Model(&procurementdomain.Order{}), filter)
	if err := query.Select("status, COUNT(*) as count").Group("status").Scan(&rows).Error; err != nil {
		return nil, err
	}
	result := make(map[string]int64, len(rows))
	for _, item := range rows {
		result[item.Status] = item.Count
	}
	return result, nil
}

func (s *Store) ListByConnectionAndTimeRange(connectionID uint, start, end time.Time) ([]procurementdomain.Order, error) {
	var orders []procurementdomain.Order
	query := preloadProcurement(s.active().Where(
		"connection_id = ? AND created_at >= ? AND created_at <= ?",
		connectionID, start, end,
	))
	if err := query.Find(&orders).Error; err != nil {
		return nil, err
	}
	if err := s.attachLocalOrders(orders); err != nil {
		return nil, err
	}
	return orders, nil
}

func (s *Store) active() *gorm.DB {
	return s.db.Where("procurement_orders.deleted_at IS NULL")
}

func preloadProcurement(query *gorm.DB) *gorm.DB {
	return query.Preload("Connection", "deleted_at IS NULL")
}

func applyFilter(query *gorm.DB, filter procurementcontract.ListFilter) *gorm.DB {
	if filter.ConnectionID > 0 {
		query = query.Where("connection_id = ?", filter.ConnectionID)
	}
	if filter.Status != "" {
		query = query.Where("status = ?", filter.Status)
	}
	if filter.LocalOrderNo != "" {
		query = query.Where("local_order_no = ?", filter.LocalOrderNo)
	}
	if filter.UpstreamOrderNo != "" {
		query = query.Where("upstream_order_no = ?", filter.UpstreamOrderNo)
	}
	if filter.CreatedFrom != nil {
		query = query.Where("created_at >= ?", *filter.CreatedFrom)
	}
	if filter.CreatedTo != nil {
		query = query.Where("created_at <= ?", *filter.CreatedTo)
	}
	return query
}

func (s *Store) attachLocalOrder(order *procurementdomain.Order) error {
	if order == nil || order.LocalOrderID == 0 {
		return nil
	}
	var local orderdomain.Order
	if err := s.db.
		Where("orders.deleted_at IS NULL").
		Preload("Items", "deleted_at IS NULL").
		First(&local, order.LocalOrderID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	snapshot := orderreader.MapOrder(local)
	order.LocalOrder = &snapshot
	return nil
}

func (s *Store) attachLocalOrders(orders []procurementdomain.Order) error {
	if len(orders) == 0 {
		return nil
	}
	ids := make([]uint, 0, len(orders))
	for i := range orders {
		if orders[i].LocalOrderID > 0 {
			ids = append(ids, orders[i].LocalOrderID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var locals []orderdomain.Order
	if err := s.db.
		Where("orders.deleted_at IS NULL AND id IN ?", ids).
		Preload("Items", "deleted_at IS NULL").
		Find(&locals).Error; err != nil {
		return err
	}
	byID := make(map[uint]procurementdomain.LocalOrder, len(locals))
	for i := range locals {
		byID[locals[i].ID] = orderreader.MapOrder(locals[i])
	}
	for i := range orders {
		if snapshot, ok := byID[orders[i].LocalOrderID]; ok {
			snapshot := snapshot
			orders[i].LocalOrder = &snapshot
		}
	}
	return nil
}

// BeginTopup claims the failed attempt and updates customer-visible state atomically.
func (s *Store) BeginTopup(p *procurementdomain.Order) (bool, error) {
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var local lifecycleOrderRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&local, p.LocalOrderID).Error; err != nil {
			return err
		}
		if local.Status != constants.OrderStatusPaid && local.Status != constants.OrderStatusFulfilling {
			return gorm.ErrRecordNotFound
		}
		res := allowed(tx.Model(&procurementdomain.Order{}), false).Where("id = ? AND status = ? AND deleted_at IS NULL AND topup_started_at IS NULL", p.ID, p.Status).Updates(map[string]any{
			"status": constants.ProcurementStatusWaitingTopup, "topup_started_at": p.TopupStartedAt,
			"topup_wallet_id": p.TopupWalletID, "topup_failed_order_id": p.TopupFailedOrderID,
			"topup_cost_minor": p.TopupCostMinor, "topup_balance_minor": p.TopupBalanceMinor, "topup_planned_minor": p.TopupPlannedMinor,
			"next_retry_at": nil, "error_message": "", "updated_at": *p.TopupStartedAt,
		})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return tx.Model(&local).Updates(map[string]any{"status": constants.OrderStatusFulfilling, "updated_at": *p.TopupStartedAt}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return err == nil, err
}

// ClaimQuote persists the attempt before contacting the quote service. An
// interrupted request must never cause an automatic second checkout.
func (s *Store) ClaimQuote(id uint) (bool, error) {
	res := allowed(s.db.Model(&procurementdomain.Order{}), false).Where("id = ? AND status = ? AND topup_quote_requested = ? AND deleted_at IS NULL", id, constants.ProcurementStatusWaitingTopup, false).Update("topup_quote_requested", true)
	return res.RowsAffected == 1, res.Error
}

// ResumeAfterTopup fences an earlier balance-only poll against a concurrent
// quote claim. Once claimed, the checkout must be reconciled by its own ID.
func (s *Store) ResumeAfterTopup(p *procurementdomain.Order) (bool, error) {
	if p.TopupQuoteRequested && p.TopupProviderID == "" {
		return false, nil
	}
	var credited *time.Time
	if p.TopupQuoteRequested {
		now := time.Now()
		credited = &now
	}
	result := s.db.Model(&procurementdomain.Order{}).
		Where("id = ? AND status = ? AND deleted_at IS NULL", p.ID, constants.ProcurementStatusWaitingTopup).
		Where("topup_quote_requested = ?", p.TopupQuoteRequested).
		Where("COALESCE(funding_status, '') = ?", p.FundingStatus).
		Where("(topup_provider_id IS NULL OR topup_provider_id = '' OR topup_provider_id = ?)", p.TopupProviderID).
		Updates(map[string]any{"topup_credited_at": credited, "status": constants.ProcurementStatusPending, "topup_provider_id": p.TopupProviderID,
			"retry_count": 0, "next_retry_at": nil, "updated_at": time.Now()})
	return result.RowsAffected == 1, result.Error
}

// ChangeFunding fences duplicate queue tasks and stale history responses.
func (s *Store) ChangeFunding(p *procurementdomain.Order, updates map[string]any) (bool, error) {
	query := s.db.Model(&procurementdomain.Order{}).
		Where("id = ? AND deleted_at IS NULL AND status = ? AND topup_provider_id = ?", p.ID, constants.ProcurementStatusWaitingTopup, p.TopupProviderID).
		Where("COALESCE(funding_status, '') = ?", p.FundingStatus)
	if p.FundingStatus == "" {
		query = allowed(query, true)
		eligible := s.db.Model(&orderdomain.Order{}).Select("id").
			Where("id = ? AND deleted_at IS NULL AND refunded_amount = 0 AND status IN ?", p.LocalOrderID, []string{constants.OrderStatusPaid, constants.OrderStatusFulfilling})
		query = query.Where("local_order_id IN (?) AND topup_quote_requested = ? AND topup_quote_expires_at > ?", eligible, true, time.Now())
	}
	result := query.Updates(updates)
	return result.RowsAffected == 1, result.Error
}

// The claim is the cut-off. A pause must never suppress reconciliation.
func allowed(q *gorm.DB, withdrawal bool) *gorm.DB {
	condition := "topup_paused = TRUE"
	if withdrawal {
		condition += " OR withdrawal_paused = TRUE"
	}
	return q.Where("NOT EXISTS (SELECT 1 FROM topup_controls WHERE topup_controls.connection_id = procurement_orders.connection_id AND (" + condition + "))")
}
func (s *Store) Control(id uint) (procurementdomain.TopupControl, error) {
	var c procurementdomain.TopupControl
	err := s.db.Where("connection_id = ?", id).Take(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return procurementdomain.TopupControl{ConnectionID: id}, nil
	}
	return c, err
}
func (s *Store) SaveControl(c procurementdomain.TopupControl) (bool, error) {
	rev := c.Revision
	c.Revision++
	var r *gorm.DB
	if rev == 0 {
		r = s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&c)
	} else {
		r = s.db.Model(&c).Where("revision = ?", rev).Select("TopupPaused", "WithdrawalPaused", "Revision", "UpdatedAt").Updates(&c)
	}
	return r.RowsAffected == 1, r.Error
}
func (s *Store) TopupRows(id uint, no string, page, size int, visit func([]procurementdomain.Order)) ([]procurementdomain.Order, int64, error) {
	query := func() *gorm.DB {
		return s.db.Model(&procurementdomain.Order{}).Where("connection_id = ? AND topup_started_at IS NOT NULL AND deleted_at IS NULL", id)
	}
	var rows, batch []procurementdomain.Order
	err := query().Select("id,status,topup_started_at,topup_credited_at,funding_completed_at,topup_planned_minor,funding_fee,funding_gross,funding_status").FindInBatches(&batch, 500, func(_ *gorm.DB, _ int) error { visit(batch); return nil }).Error
	if err != nil {
		return nil, 0, err
	}
	q := query()
	if no != "" {
		q = q.Where("local_order_no = ? OR topup_provider_id = ? OR funding_tx_id = ?", no, no, no)
	}
	var total int64
	if err = q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = q.Select("id, local_order_no,status,topup_started_at,topup_credited_at,topup_cost_minor,topup_balance_minor,topup_planned_minor,topup_provider_id,topup_quote_amount,funding_status,funding_reason,funding_id,funding_tx_id,funding_fee,funding_gross,funding_completed_at").Order("id DESC").Limit(size).Offset((page - 1) * size).Find(&rows).Error
	return rows, total, err
}
