package paymentcallbackhttp

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/constants"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"

	"github.com/gin-gonic/gin"
)

type bodyCallbackServiceStub struct {
	handle func(*paymentdomain.PaymentChannel, map[string][]string, []byte) (*paymentdomain.Payment, error)
}

func (s bodyCallbackServiceStub) HandleSyncCallback(channel *paymentdomain.PaymentChannel, form map[string][]string, body []byte) (*paymentdomain.Payment, error) {
	return s.handle(channel, form, body)
}

func (bodyCallbackServiceStub) HandleWechatWebhook(WechatWebhookInput) (*paymentdomain.Payment, string, error) {
	return nil, "", errors.New("unexpected wechat callback")
}

type bodyCallbackPaymentLookupStub struct {
	payment *paymentdomain.Payment
	err     error
}

func (s bodyCallbackPaymentLookupStub) GetByGatewayOrderNo(string) (*paymentdomain.Payment, error) {
	return s.payment, s.err
}

func (s bodyCallbackPaymentLookupStub) GetLatestByProviderRef(string) (*paymentdomain.Payment, error) {
	return s.payment, s.err
}

type bodyCallbackChannelLookupStub struct {
	channel *paymentdomain.PaymentChannel
	err     error
}

func (s bodyCallbackChannelLookupStub) GetByID(uint) (*paymentdomain.PaymentChannel, error) {
	return s.channel, s.err
}

const bepusdtCallbackTestBody = `{"trade_id":"trade-1","order_id":"order-1","status":2,"signature":"signed-payload"}`

func TestBepusdtCallbackCanRetryAfterProcessingFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	payment := &paymentdomain.Payment{ID: 1, ChannelID: 2, Status: constants.PaymentStatusSuccess}
	channel := &paymentdomain.PaymentChannel{ID: 2, ProviderType: constants.PaymentProviderBepusdt}
	attempts := 0
	handler := NewHandler(bodyCallbackServiceStub{
		handle: func(gotChannel *paymentdomain.PaymentChannel, _ map[string][]string, body []byte) (*paymentdomain.Payment, error) {
			if gotChannel != channel || string(body) != bepusdtCallbackTestBody {
				t.Error("callback must reach the application with the original channel and payload")
			}
			attempts++
			if attempts == 1 {
				return nil, errors.New("temporary database failure")
			}
			return payment, nil
		},
	}, bodyCallbackPaymentLookupStub{payment: payment}, bodyCallbackChannelLookupStub{channel: channel}, nil)
	router := gin.New()
	RegisterRoutes(router.Group("/api/v1"), handler)
	server := httptest.NewServer(router)
	defer server.Close()

	// BEpusdt acknowledges an HTTP 200 response without inspecting its body.
	for attempt := 1; attempt <= 2; attempt++ {
		resp, err := server.Client().Post(server.URL+"/api/v1/payments/callback", "application/json", strings.NewReader(bepusdtCallbackTestBody))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if attempt == 1 {
			if resp.StatusCode != http.StatusInternalServerError || string(body) != constants.BepusdtCallbackFail {
				t.Fatalf("failed processing must request a retry, got HTTP %d %q", resp.StatusCode, body)
			}
		} else if resp.StatusCode != http.StatusOK || string(body) != constants.BepusdtCallbackSuccess {
			t.Fatalf("successful processing must acknowledge delivery, got HTTP %d %q", resp.StatusCode, body)
		}
	}
	if attempts != 2 {
		t.Fatalf("expected both delivery attempts to reach the application, got %d", attempts)
	}
}

func TestBepusdtCallbackLookupFailuresDoNotAcknowledgeDelivery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	payment := &paymentdomain.Payment{ID: 1, ChannelID: 2}
	channel := &paymentdomain.PaymentChannel{ID: 2, ProviderType: constants.PaymentProviderBepusdt}
	for _, tc := range []struct {
		name     string
		payments bodyCallbackPaymentLookupStub
		channels bodyCallbackChannelLookupStub
	}{
		{"payment lookup error", bodyCallbackPaymentLookupStub{err: errors.New("database unavailable")}, bodyCallbackChannelLookupStub{channel: channel}},
		{"payment not found", bodyCallbackPaymentLookupStub{}, bodyCallbackChannelLookupStub{channel: channel}},
		{"channel lookup error", bodyCallbackPaymentLookupStub{payment: payment}, bodyCallbackChannelLookupStub{err: errors.New("database unavailable")}},
		{"channel not found", bodyCallbackPaymentLookupStub{payment: payment}, bodyCallbackChannelLookupStub{}},
		{"provider mismatch", bodyCallbackPaymentLookupStub{payment: payment}, bodyCallbackChannelLookupStub{channel: &paymentdomain.PaymentChannel{ID: 2, ProviderType: constants.PaymentProviderEpusdt}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewHandler(bodyCallbackServiceStub{handle: func(*paymentdomain.PaymentChannel, map[string][]string, []byte) (*paymentdomain.Payment, error) {
				t.Error("invalid callback target must not reach the application")
				return payment, nil
			}}, tc.payments, tc.channels, nil)
			router := gin.New()
			RegisterRoutes(router.Group("/api/v1"), handler)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/payments/callback", strings.NewReader(bepusdtCallbackTestBody))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			if w.Code != http.StatusInternalServerError || w.Body.String() != constants.BepusdtCallbackFail {
				t.Fatalf("unprocessed delivery must remain retryable, got HTTP %d %q", w.Code, w.Body.String())
			}
		})
	}
}

func TestOtherBodyCallbackFailuresPreserveProtocolResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"epusdt", `{"pid":"1000","trade_id":"trade-1","order_id":"order-1","signature":"x"}`, constants.EpusdtCallbackFail},
		{"tokenpay", `{"Signature":"x","OutOrderId":"order-1","Id":"trade-1"}`, constants.TokenPayCallbackFail},
		{"okpay", `{"sign":"x","data":{"order_id":"trade-1","unique_id":"order-1"}}`, constants.OkpayCallbackFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewHandler(bodyCallbackServiceStub{}, bodyCallbackPaymentLookupStub{}, bodyCallbackChannelLookupStub{}, nil)
			router := gin.New()
			RegisterRoutes(router.Group("/api/v1"), handler)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/payments/callback", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			if w.Code != http.StatusOK || w.Body.String() != tc.want {
				t.Fatalf("unexpected existing protocol response: HTTP %d %q", w.Code, w.Body.String())
			}
		})
	}
}
