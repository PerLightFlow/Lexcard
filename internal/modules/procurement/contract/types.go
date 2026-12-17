package contract

import (
	"context"
	"time"

	procurementdomain "github.com/dujiao-next/internal/modules/procurement/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
)

type ListFilter struct {
	ConnectionID    uint
	Status          string
	LocalOrderNo    string
	UpstreamOrderNo string
	CreatedFrom     *time.Time
	CreatedTo       *time.Time
	Page            int
	PageSize        int
}

type Fulfillment struct {
	Type         string
	Status       string
	Payload      string
	DeliveryData jsonmap.JSON
	DeliveredAt  *time.Time
}

type CreateOrderRequest struct {
	SKUID             uint
	Quantity          int
	ManualFormData    jsonmap.JSON
	DownstreamOrderNo string
	TraceID           string
	CallbackURL       string
}

type CreateOrderResult struct {
	OK           bool
	OrderID      uint
	OrderNo      string
	Status       string
	Amount       string
	Currency     string
	ErrorCode    string
	ErrorMessage string
}

type UpstreamOrder struct {
	OrderID        uint
	OrderNo        string
	Status         string
	Amount         string
	RefundedAmount string
	Currency       string
	Fulfillment    *Fulfillment
	RefundRecords  []jsonmap.JSON
}

type UpstreamConnection interface {
	CallbackURL() string
	RetryMax() int
	RetryIntervals() string
	CreateOrder(ctx context.Context, request CreateOrderRequest) (*CreateOrderResult, error)
	GetOrder(ctx context.Context, orderID uint) (*UpstreamOrder, error)
	CancelOrder(ctx context.Context, orderID uint) error
}

// UseCase 是支付、HTTP、上游回调与 Worker 共享的正式采购应用契约。
type UseCase interface {
	CreateForOrder(orderID uint) error
	SubmitToUpstream(procurementOrderID uint) error
	PollUpstreamStatus(procurementOrderID uint) error
	SyncAcceptedOrders()
	HandleUpstreamCallback(procurementOrderID uint, upstreamStatus string, fulfillment *Fulfillment) error
	GetByID(id uint) (*procurementdomain.Order, error)
	GetByLocalOrderNo(localOrderNo string) (*procurementdomain.Order, error)
	List(filter ListFilter) ([]procurementdomain.Order, int64, error)
	StatsByStatus(filter ListFilter) (map[string]int64, error)
	FillParentOrderNo(order *procurementdomain.Order)
	RetryManual(id uint) error
	CancelManual(id uint) error
}

// All minor units in this request are USD cents. The checkout is quote-only.
type TopupPreviewRequest struct {
	TraceID      string `json:"trace"`
	ConnectionID uint   `json:"connection"`
	WalletID     uint   `json:"wallet"`
	Balance      int64  `json:"balance"`
	Minor        int64  `json:"minor"`
}
type TopupQuote struct {
	ID        string    `json:"id"`
	Asset     string    `json:"asset"`
	Network   string    `json:"network"`
	Address   string    `json:"address"`
	Amount    string    `json:"amount"`
	ExpiresAt time.Time `json:"expires_at"`
}
type TopupPreviewer interface {
	Credit(context.Context, CreditCheck) (CreditStatus, error)
	Preview(context.Context, TopupPreviewRequest) (TopupQuote, error)
}

// An exchange receipt is not a supplier credit. Only the checkout reader reports credit.
type FundingRequest struct {
	Action       string `json:"action"`
	TraceID      string `json:"trace"`
	ConnectionID uint   `json:"connection"`
	WalletID     uint   `json:"wallet"`
	Minor        int64  `json:"minor"`
	TopupQuote
}
type FundingResult struct {
	WithdrawalID string `json:"withdrawal_id"`
	TxID         string `json:"tx_id"`
	Status       string `json:"status"`
	Reason       string `json:"reason"`
	Fee          string `json:"fee"`
	Gross        string `json:"gross"`
}
type FundingGateway interface {
	Fund(context.Context, FundingRequest) (FundingResult, error)
}
type CreditCheck struct {
	Action string `json:"action"`
	ID     string `json:"id"`
	TopupPreviewRequest
}
type CreditStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}
