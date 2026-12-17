package procurement_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	procurementapp "github.com/dujiao-next/internal/modules/procurement/application"
	procurementdomain "github.com/dujiao-next/internal/modules/procurement/domain"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"

	mappingdomain "github.com/dujiao-next/internal/modules/catalog/mapping/domain"

	"github.com/dujiao-next/internal/constants"
	procurementcontract "github.com/dujiao-next/internal/modules/procurement/contract"
	siteconnectionapp "github.com/dujiao-next/internal/modules/siteconnection/application"
)

// ── SubmitToUpstream tests ──

func TestSubmitToUpstream_Success(t *testing.T) {
	db := setupProcurementTestDB(t)

	order := createProcTestOrder(t, db, "PROC-SUBMIT-001", constants.OrderStatusPaid, constants.FulfillmentTypeUpstream)
	// 创建 product mapping 和 sku mapping
	pm := &mappingdomain.Mapping{
		ConnectionID:      1,
		LocalProductID:    1,
		UpstreamProductID: 101,
		IsActive:          true,
	}
	db.Create(pm)
	sm := &mappingdomain.SKUMapping{
		ProductMappingID: pm.ID,
		LocalSKUID:       1,
		UpstreamSKUID:    201,
		UpstreamIsActive: true,
	}
	db.Create(sm)

	// mock upstream server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"order_id": 999,
			"order_no": "UP-999",
			"status":   "accepted",
			"amount":   "50.00",
			"currency": "CNY",
		})
	}))
	defer server.Close()

	connSvc := newTestSiteConnectionService(db, "test-key", t.TempDir())
	conn, err := connSvc.Create(siteconnectionapp.CreateInput{
		Name:      "test-upstream",
		BaseURL:   server.URL,
		ApiKey:    "key",
		ApiSecret: "secret",
		Protocol:  constants.ConnectionProtocolDujiaoNext,
	})
	if err != nil {
		t.Fatalf("create connection: %v", err)
	}

	proc := createTestProcurementOrder(t, db, conn.ID, order.ID, order.OrderNo, "pending")

	svc := newTestProcurementService(db, connSvc)

	if err := svc.SubmitToUpstream(proc.ID); err != nil {
		t.Fatalf("SubmitToUpstream: %v", err)
	}

	// 验证采购单状态 = accepted
	var updatedProc ProcurementOrder
	db.First(&updatedProc, proc.ID)
	if updatedProc.Status != "accepted" {
		t.Errorf("expected procurement status 'accepted', got %q", updatedProc.Status)
	}
	if updatedProc.UpstreamOrderID != 999 {
		t.Errorf("expected upstream_order_id=999, got %d", updatedProc.UpstreamOrderID)
	}

	// 验证本地订单状态 = fulfilling
	var updatedOrder orderdomain.Order
	db.First(&updatedOrder, order.ID)
	if updatedOrder.Status != constants.OrderStatusFulfilling {
		t.Errorf("expected order status %q, got %q", constants.OrderStatusFulfilling, updatedOrder.Status)
	}
}

func TestSubmitToUpstream_NonRetryableError_Rejects(t *testing.T) {
	db := setupProcurementTestDB(t)

	order := createProcTestOrder(t, db, "PROC-NONRETRY-001", constants.OrderStatusFulfilling, constants.FulfillmentTypeUpstream)
	pm := &mappingdomain.Mapping{ConnectionID: 1, LocalProductID: 1, UpstreamProductID: 101, IsActive: true}
	db.Create(pm)
	sm := &mappingdomain.SKUMapping{ProductMappingID: pm.ID, LocalSKUID: 1, UpstreamSKUID: 201, UpstreamIsActive: true}
	db.Create(sm)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"ok":            false,
			"error_code":    "product_out_of_stock",
			"error_message": "product out of stock",
		})
	}))
	defer server.Close()

	connSvc := newTestSiteConnectionService(db, "test-key", t.TempDir())
	conn, _ := connSvc.Create(siteconnectionapp.CreateInput{
		Name: "test-upstream", BaseURL: server.URL,
		ApiKey: "key", ApiSecret: "secret", Protocol: constants.ConnectionProtocolDujiaoNext,
	})

	proc := createTestProcurementOrder(t, db, conn.ID, order.ID, order.OrderNo, "pending")
	svc := newTestProcurementService(db, connSvc)

	// 不可重试错误应返回 error
	_ = svc.SubmitToUpstream(proc.ID)

	// 验证采购单状态 = rejected
	var updatedProc ProcurementOrder
	db.First(&updatedProc, proc.ID)
	if updatedProc.Status != "rejected" {
		t.Errorf("expected procurement status 'rejected', got %q", updatedProc.Status)
	}

	// 验证本地订单状态回退到 paid
	var updatedOrder orderdomain.Order
	db.First(&updatedOrder, order.ID)
	if updatedOrder.Status != constants.OrderStatusPaid {
		t.Errorf("expected order status %q after rejection, got %q", constants.OrderStatusPaid, updatedOrder.Status)
	}
}

func TestSubmitToUpstream_RetryableError_Retries(t *testing.T) {
	db := setupProcurementTestDB(t)

	order := createProcTestOrder(t, db, "PROC-RETRY-001", constants.OrderStatusFulfilling, constants.FulfillmentTypeUpstream)
	pm := &mappingdomain.Mapping{ConnectionID: 1, LocalProductID: 1, UpstreamProductID: 101, IsActive: true}
	db.Create(pm)
	sm := &mappingdomain.SKUMapping{ProductMappingID: pm.ID, LocalSKUID: 1, UpstreamSKUID: 201, UpstreamIsActive: true}
	db.Create(sm)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"ok":            false,
			"error_code":    "server_error",
			"error_message": "temporary failure",
		})
	}))
	defer server.Close()

	connSvc := newTestSiteConnectionService(db, "test-key", t.TempDir())
	conn, _ := connSvc.Create(siteconnectionapp.CreateInput{
		Name: "test-upstream", BaseURL: server.URL,
		ApiKey: "key", ApiSecret: "secret", Protocol: constants.ConnectionProtocolDujiaoNext,
		RetryMax: 3,
	})

	proc := createTestProcurementOrder(t, db, conn.ID, order.ID, order.OrderNo, "pending")
	svc := newTestProcurementService(db, connSvc)

	// 可重试错误不应返回 error（已入队重试）
	if err := svc.SubmitToUpstream(proc.ID); err != nil {
		t.Fatalf("expected no error for retryable failure, got: %v", err)
	}

	// 验证采购单状态 = failed（而非 rejected）
	var updatedProc ProcurementOrder
	db.First(&updatedProc, proc.ID)
	if updatedProc.Status != "failed" {
		t.Errorf("expected procurement status 'failed', got %q", updatedProc.Status)
	}
	if updatedProc.RetryCount != 1 {
		t.Errorf("expected retry_count=1, got %d", updatedProc.RetryCount)
	}
}

func TestHandleSubmitFailure_MaxRetriesExhausted(t *testing.T) {
	db := setupProcurementTestDB(t)

	order := createProcTestOrder(t, db, "PROC-MAXRETRY-001", constants.OrderStatusFulfilling, constants.FulfillmentTypeUpstream)
	productMapping := &mappingdomain.Mapping{ConnectionID: 1, LocalProductID: 1, UpstreamProductID: 101, IsActive: true}
	db.Create(productMapping)
	db.Create(&mappingdomain.SKUMapping{
		ProductMappingID: productMapping.ID,
		LocalSKUID:       1,
		UpstreamSKUID:    201,
		UpstreamIsActive: true,
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":            false,
			"error_code":    "server_error",
			"error_message": "timeout after retries",
		})
	}))
	defer server.Close()

	connSvc := newTestSiteConnectionService(db, "test-key", t.TempDir())
	conn, err := connSvc.Create(siteconnectionapp.CreateInput{
		Name: "test-upstream", BaseURL: server.URL,
		ApiKey: "key", ApiSecret: "secret", Protocol: constants.ConnectionProtocolDujiaoNext,
		RetryMax: 2, RetryIntervals: "[30,60]",
	})
	if err != nil {
		t.Fatalf("create connection: %v", err)
	}

	proc := createTestProcurementOrder(t, db, conn.ID, order.ID, order.OrderNo, "failed")
	// 设置 retry_count 已达上限
	db.Model(proc).Update("retry_count", 2)

	svc := newTestProcurementService(db, connSvc)

	// 通过公开提交入口验证：可重试错误在次数耗尽后仍必须转为 rejected。
	_ = svc.SubmitToUpstream(proc.ID)

	// 验证采购单状态 = rejected
	var updatedProc ProcurementOrder
	db.First(&updatedProc, proc.ID)
	if updatedProc.Status != "rejected" {
		t.Errorf("expected procurement status 'rejected', got %q", updatedProc.Status)
	}

	// 验证本地订单回退到 paid
	var updatedOrder orderdomain.Order
	db.First(&updatedOrder, order.ID)
	if updatedOrder.Status != constants.OrderStatusPaid {
		t.Errorf("expected order status %q, got %q", constants.OrderStatusPaid, updatedOrder.Status)
	}
}

func TestCancelManual_AcceptedKeepsStatusWhenUpstreamRefuses(t *testing.T) {
	db := setupProcurementTestDB(t)
	order := createProcTestOrder(t, db, "PROC-CANCEL-001", constants.OrderStatusFulfilling, constants.FulfillmentTypeUpstream)

	// 上游已支付的订单不允许取消
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": "cancel_not_allowed"})
	}))
	defer server.Close()

	connSvc := newTestSiteConnectionService(db, "test-key", t.TempDir())
	conn, err := connSvc.Create(siteconnectionapp.CreateInput{
		Name: "test-upstream", BaseURL: server.URL, ApiKey: "key", ApiSecret: "secret",
		Protocol: constants.ConnectionProtocolDujiaoNext,
	})
	if err != nil {
		t.Fatalf("create connection: %v", err)
	}
	proc := createTestProcurementOrder(t, db, conn.ID, order.ID, order.OrderNo, constants.ProcurementStatusAccepted)
	db.Model(proc).Update("upstream_order_id", 999)

	svc := newTestProcurementService(db, connSvc)
	if err := svc.CancelManual(proc.ID); !errors.Is(err, procurementcontract.ErrUpstreamCancelRefused) {
		t.Fatalf("expected ErrUpstreamCancelRefused, got %v", err)
	}
	var reloaded ProcurementOrder
	db.First(&reloaded, proc.ID)
	if reloaded.Status != constants.ProcurementStatusAccepted {
		t.Fatalf("expected procurement to stay accepted, got %q", reloaded.Status)
	}
}

// 上游以非 200 + 错误码拒单（如余额不足）时按错误码判断，不可重试的直接拒绝，不反复打上游。
func TestSubmitToUpstream_HTTPErrorWithNonRetryableCode_Rejects(t *testing.T) {
	db := setupProcurementTestDB(t)
	order := createProcTestOrder(t, db, "PROC-HTTP402-001", constants.OrderStatusFulfilling, constants.FulfillmentTypeUpstream)
	pm := &mappingdomain.Mapping{ConnectionID: 1, LocalProductID: 1, UpstreamProductID: 101, IsActive: true}
	db.Create(pm)
	db.Create(&mappingdomain.SKUMapping{ProductMappingID: pm.ID, LocalSKUID: 1, UpstreamSKUID: 201, UpstreamIsActive: true})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": "insufficient_balance", "error_message": "balance not enough"})
	}))
	defer server.Close()

	connSvc := newTestSiteConnectionService(db, "test-key", t.TempDir())
	conn, _ := connSvc.Create(siteconnectionapp.CreateInput{
		Name: "test-upstream", BaseURL: server.URL,
		ApiKey: "key", ApiSecret: "secret", Protocol: constants.ConnectionProtocolDujiaoNext,
	})
	proc := createTestProcurementOrder(t, db, conn.ID, order.ID, order.OrderNo, "pending")
	_ = newTestProcurementService(db, connSvc).SubmitToUpstream(proc.ID)

	var updated ProcurementOrder
	db.First(&updated, proc.ID)
	if updated.Status != constants.ProcurementStatusRejected || updated.RetryCount != 0 {
		t.Fatalf("expected rejected without retries, got status=%q retry_count=%d", updated.Status, updated.RetryCount)
	}
}

// 本地订单已退款时（如巡检补投历史积压单），不能再去上游下单扣款。
func TestSubmitToUpstream_LocalOrderRefunded_RejectsWithoutCallingUpstream(t *testing.T) {
	db := setupProcurementTestDB(t)
	order := createProcTestOrder(t, db, "PROC-REFUNDED-001", constants.OrderStatusRefunded, constants.FulfillmentTypeUpstream)
	pm := &mappingdomain.Mapping{ConnectionID: 1, LocalProductID: 1, UpstreamProductID: 101, IsActive: true}
	db.Create(pm)
	db.Create(&mappingdomain.SKUMapping{ProductMappingID: pm.ID, LocalSKUID: 1, UpstreamSKUID: 201, UpstreamIsActive: true})

	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "order_id": 999, "order_no": "UP-999"})
	}))
	defer server.Close()

	connSvc := newTestSiteConnectionService(db, "test-key", t.TempDir())
	conn, _ := connSvc.Create(siteconnectionapp.CreateInput{
		Name: "test-upstream", BaseURL: server.URL,
		ApiKey: "key", ApiSecret: "secret", Protocol: constants.ConnectionProtocolDujiaoNext,
	})
	proc := createTestProcurementOrder(t, db, conn.ID, order.ID, order.OrderNo, "failed")
	if err := newTestProcurementService(db, connSvc).SubmitToUpstream(proc.ID); err != nil {
		t.Fatalf("SubmitToUpstream: %v", err)
	}

	var updated ProcurementOrder
	db.First(&updated, proc.ID)
	if called || updated.Status != constants.ProcurementStatusRejected {
		t.Fatalf("expected rejected without upstream call, got called=%v status=%q", called, updated.Status)
	}
}

// 下单响应回来前采购单已被回调推进或被管理员取消：不回退状态，但必须补记上游订单号供对账与退款同步。
func TestSubmitToUpstream_StatusChangedDuringRequest_KeepsStatusAndRecordsUpstreamOrder(t *testing.T) {
	for _, concurrent := range []string{constants.ProcurementStatusFulfilled, constants.ProcurementStatusCanceled} {
		t.Run(concurrent, func(t *testing.T) {
			db := setupProcurementTestDB(t)
			order := createProcTestOrder(t, db, "PROC-RACE-"+concurrent, constants.OrderStatusPaid, constants.FulfillmentTypeUpstream)
			pm := &mappingdomain.Mapping{ConnectionID: 1, LocalProductID: 1, UpstreamProductID: 101, IsActive: true}
			db.Create(pm)
			db.Create(&mappingdomain.SKUMapping{ProductMappingID: pm.ID, LocalSKUID: 1, UpstreamSKUID: 201, UpstreamIsActive: true})

			var procID uint
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				db.Model(&ProcurementOrder{}).Where("id = ?", procID).Update("status", concurrent)
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"ok": true, "order_id": 999, "order_no": "UP-999", "amount": "50.00", "currency": "CNY"})
			}))
			defer server.Close()

			connSvc := newTestSiteConnectionService(db, "test-key", t.TempDir())
			conn, _ := connSvc.Create(siteconnectionapp.CreateInput{
				Name: "test-upstream", BaseURL: server.URL,
				ApiKey: "key", ApiSecret: "secret", Protocol: constants.ConnectionProtocolDujiaoNext,
			})
			procID = createTestProcurementOrder(t, db, conn.ID, order.ID, order.OrderNo, "pending").ID
			if err := newTestProcurementService(db, connSvc).SubmitToUpstream(procID); err != nil {
				t.Fatalf("SubmitToUpstream: %v", err)
			}

			var updated ProcurementOrder
			db.First(&updated, procID)
			if updated.Status != concurrent || updated.UpstreamOrderID != 999 || updated.UpstreamOrderNo != "UP-999" {
				t.Fatalf("expected status=%q with upstream order recorded, got status=%q upstream_order_id=%d no=%q",
					concurrent, updated.Status, updated.UpstreamOrderID, updated.UpstreamOrderNo)
			}
		})
	}
}

type topupQueue struct {
	recordingEnqueuer
	polls int
}

func (q *topupQueue) EnqueuePoll(uint, time.Duration) error { q.polls++; return nil }

type quoteStub struct {
	lost        bool
	credit      procurementcontract.CreditStatus
	withdrawals int
	calls       int
	req         procurementcontract.TopupPreviewRequest
}

func (q *quoteStub) Preview(_ context.Context, req procurementcontract.TopupPreviewRequest) (procurementcontract.TopupQuote, error) {
	q.calls++
	q.req = req
	return procurementcontract.TopupQuote{
		ID: "test-checkout", Asset: "USDT", Network: "BEP20", Address: "0x1111111111111111111111111111111111111111", Amount: "6.12", ExpiresAt: time.Now().Add(time.Minute),
	}, nil
}

func (q *quoteStub) Credit(_ context.Context, req procurementcontract.CreditCheck) (procurementcontract.CreditStatus, error) {
	if req.ID != "test-checkout" || req.TraceID != q.req.TraceID {
		return procurementcontract.CreditStatus{}, errors.New("unexpected checkout")
	}
	return q.credit, nil
}
func (q *quoteStub) Fund(_ context.Context, req procurementcontract.FundingRequest) (procurementcontract.FundingResult, error) {
	if req.Action == "submit" {
		q.withdrawals++
		if q.lost {
			return procurementcontract.FundingResult{}, context.DeadlineExceeded
		}
	} else if req.Action == "status" {
		return procurementcontract.FundingResult{Status: "completed", WithdrawalID: "wid", TxID: "0x" + strings.Repeat("a", 64), Fee: "0.01", Gross: "6.13"}, nil
	} else {
		return procurementcontract.FundingResult{}, errors.New("unexpected action")
	}
	if req.ID != "test-checkout" || req.WalletID != q.req.WalletID || req.Minor != q.req.Minor {
		return procurementcontract.FundingResult{}, errors.New("unexpected intent")
	}
	return procurementcontract.FundingResult{Status: "processing", WithdrawalID: "wid", Fee: "0.01", Gross: "6.13"}, nil
}

func TestTopupWatch(t *testing.T) {
	for _, scenario := range []string{"shortfall", "lost-response", "minimum", "not-canceled", "refund", "account-changed", "second-failure", "sufficient", "ambiguous", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			db := setupProcurementTestDB(t)
			local := createProcTestOrder(t, db, "TOPUP-1", constants.OrderStatusPaid, constants.FulfillmentTypeUpstream)
			pm := &mappingdomain.Mapping{ConnectionID: 1, LocalProductID: 1, UpstreamProductID: 101, IsActive: true}
			db.Create(pm)
			db.Create(&mappingdomain.SKUMapping{ProductMappingID: pm.ID, LocalSKUID: 1, UpstreamSKUID: 201, UpstreamIsActive: true, UpstreamPrice: money.FromDecimal(decimal.NewFromInt(4))})
			var funded atomic.Bool
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				respond := func(m map[string]any) { json.NewEncoder(w).Encode(m) }
				switch r.URL.Path {
				case "/api/v1/upstream/orders":
					var body struct {
						No string `json:"downstream_order_no"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.No != local.OrderNo {
						t.Error("wrong downstream order")
					}
					if attempts.Add(1) > 1 && scenario != "second-failure" {
						respond(map[string]any{"ok": true, "order_id": 12, "order_no": "NEW", "status": "accepted", "amount": "7.23", "currency": "USD"})
						return
					}
					if scenario == "minimum" {
						w.WriteHeader(402)
						respond(map[string]any{"ok": false, "error_code": "insufficient_balance"})
						return
					}
					id := 11
					if scenario == "ambiguous" {
						id = 0
					}
					respond(map[string]any{"ok": false, "status": "canceled", "order_id": id, "error_code": "payment_failed"})
				case "/api/v1/upstream/orders/11":
					status := "canceled"
					if scenario == "not-canceled" {
						status = "paid"
					}
					respond(map[string]any{"ok": true, "order_id": 11, "status": status, "amount": "7.23", "currency": "USD"})
				case "/api/v1/upstream/ping":
					balance := "1.11"
					user := 23
					if funded.Load() || scenario == "sufficient" {
						balance = "10.00"
						if scenario == "account-changed" {
							user++
						}
					}
					respond(map[string]any{"ok": true, "user_id": user, "balance": balance, "currency": "USD"})
				default:
					t.Errorf("unexpected upstream request: %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			connections := newTestSiteConnectionService(db, "test-key", t.TempDir())
			conn, err := connections.Create(siteconnectionapp.CreateInput{Name: "test", BaseURL: server.URL, ApiKey: "key", ApiSecret: "secret", Protocol: constants.ConnectionProtocolDujiaoNext})
			if err != nil {
				t.Fatal(err)
			}
			proc := createTestProcurementOrder(t, db, conn.ID, local.ID, local.OrderNo, "pending")
			q := &topupQueue{}
			opts := procurementOptions(db, connections)
			opts.Queue = q
			preview := &quoteStub{lost: scenario == "lost-response"}
			opts.TopupPreview = preview
			opts.Funding = preview
			opts.TopupWatchConnectionID = conn.ID
			svc := procurementapp.NewService(opts)
			err = svc.SubmitToUpstream(proc.ID)
			read := func() *ProcurementOrder {
				p, e := opts.Repository.GetByID(proc.ID)
				if e != nil || p == nil {
					t.Fatal(e)
				}
				return p
			}
			p := read()
			if scenario == "not-canceled" || scenario == "sufficient" || scenario == "ambiguous" {
				if p.Status != "rejected" || q.polls != 0 {
					t.Fatalf("unexpected topup %s", p.Status)
				}
				return
			}
			planned := int64(612)
			if scenario == "minimum" {
				planned = 500
			}
			if err != nil || p.Status != "waiting_topup" || p.TopupPlannedMinor != planned || q.polls != 1 {
				t.Fatalf("waiting: %+v, err=%v", p, err)
			}
			customer, _ := opts.Orders.GetByID(local.ID)
			control := procurementdomain.TopupControl{ConnectionID: conn.ID}
			toggle := func(a, b bool) {
				t.Helper()
				control.TopupPaused = a
				control.WithdrawalPaused = b
				if saved, e := svc.UpdateControl(control); !saved || e != nil {
					t.Fatal("toggle", e)
				}
				if saved, _ := svc.UpdateControl(control); saved {
					t.Fatal("stale write")
				}
				control.Revision++
			}
			if scenario == "shortfall" {
				toggle(true, false)
				if e := svc.PollUpstreamStatus(proc.ID); e != nil || preview.calls != 0 {
					t.Fatal("quote while paused", e)
				}
				toggle(false, true)
			}
			if customer.Status != "fulfilling" {
				t.Fatalf("customer status %s", customer.Status)
			}
			if err := svc.PollUpstreamStatus(proc.ID); err != nil || len(q.submitted) != 0 {
				t.Fatal("premature resume", err)
			}
			if scenario == "shortfall" {
				if e := svc.PollUpstreamStatus(proc.ID); e != nil || preview.withdrawals != 0 || preview.calls != 1 {
					t.Fatal("withdrawal while paused", e)
				}
				toggle(false, false)
			}
			if err := svc.PollUpstreamStatus(proc.ID); err != nil {
				t.Fatal(err)
			}
			if preview.calls != 1 || preview.req.Minor != planned || preview.req.WalletID != 23 || read().TopupProviderID != "test-checkout" {
				t.Fatalf("unexpected quote %+v", preview)
			}
			// A poll started before checkout creation must not resume on a stale balance-only snapshot.
			store := opts.Repository.(interface {
				ResumeAfterTopup(*ProcurementOrder) (bool, error)
			})
			if won, err := store.ResumeAfterTopup(p); err != nil || won {
				t.Fatal("stale poll bypassed credit check", err)
			}
			if err := svc.CancelManual(proc.ID); !errors.Is(err, procurementcontract.ErrStatusInvalid) {
				t.Fatal("canceled in-flight withdrawal", err)
			}
			if scenario == "shortfall" {
				toggle(true, true)
			}
			if preview.lost {
				if read().FundingStatus != "unknown" || preview.withdrawals != 1 {
					t.Fatal("lost response not fenced")
				}
			} else if preview.withdrawals != 1 || read().FundingStatus != "processing" || read().FundingGross != "6.13" || len(q.submitted) != 0 {
				t.Fatal("withdrawal must not resume procurement")
			}
			if scenario == "refund" {
				db.Model(local).Update("status", "refunded")
			}
			if scenario == "expired" {
				db.Model(proc).Update("topup_started_at", time.Now().Add(-time.Hour))
			}
			funded.Store(true)
			svc = procurementapp.NewService(opts)
			for _, state := range []procurementcontract.CreditStatus{{ID: "test-checkout", Status: "WINDOW_CLOSED"}, {ID: "other", Status: "CREDITED"}, {ID: "test-checkout", Status: "PENDING"}} {
				preview.credit = state
				if err := svc.PollUpstreamStatus(proc.ID); err != nil || len(q.submitted) != 0 {
					t.Fatal("unrelated balance resumed procurement", err)
				}
			}
			if preview.withdrawals != 1 || read().FundingStatus != "completed" || read().FundingTxID == "" {
				t.Fatal("failed to reconcile once")
			}
			preview.credit = procurementcontract.CreditStatus{ID: "test-checkout", Status: "CREDITED"}
			for i := 0; i < 2; i++ {
				if err := svc.PollUpstreamStatus(proc.ID); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "refund" || scenario == "account-changed" || scenario == "expired" {
				if len(q.submitted) != 0 {
					t.Fatal("unexpected resume")
				}
				return
			}
			if len(q.submitted) != 1 || q.submitted[0] != proc.ID {
				t.Fatalf("submit count %v", q.submitted)
			}
			if scenario == "shortfall" {
				data, e := svc.Dashboard("test-checkout", 1, 10)
				blob, _ := json.Marshal(data["stats"])
				if e != nil || data["total"] != int64(1) || strings.Count(string(blob), `"Fees":"0.01"`) != 3 || strings.Count(string(blob), `"USD":"6.12"`) != 3 {
					t.Fatalf("dashboard %s %v", blob, e)
				}
			}
			err = svc.SubmitToUpstream(proc.ID)
			if scenario == "second-failure" {
				if read().Status != "rejected" {
					t.Fatal("repeated topup")
				}
			} else if err != nil || read().Status != "accepted" || read().UpstreamOrderID != 12 {
				t.Fatal("retry failed", err)
			}
		})
	}
}
