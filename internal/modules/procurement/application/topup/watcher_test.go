package topup

import (
	pc "github.com/dujiao-next/internal/modules/procurement/contract"
	"testing"
	"time"
)

func TestUSDMinor(t *testing.T) {
	for _, raw := range []string{"", "-1", "1.001", "1e2", "NaN", "0.011", "1,000", "9000000000000000000"} {
		if _, ok := usdMinor(raw); ok {
			t.Errorf("accepted %q", raw)
		}
	}
	if amount, ok := usdMinor("7.01"); !ok || amount != 701 {
		t.Fatal(amount)
	}
}

func TestValidateQuote(t *testing.T) {
	now := time.Now()
	base := pc.TopupQuote{ID: "test", Asset: "USDT", Network: "BEP20", Address: "0x1111111111111111111111111111111111111111", Amount: "7.0123", ExpiresAt: now.Add(time.Minute)}
	if !validQuote(base, now) {
		t.Fatal("valid quote rejected")
	}
	for _, mutate := range []func(*pc.TopupQuote){
		func(q *pc.TopupQuote) { q.Asset = "USDC" },
		func(q *pc.TopupQuote) { q.Network = "Polygon" },
		func(q *pc.TopupQuote) { q.Amount = "0" },
		func(q *pc.TopupQuote) { q.Amount = "-1" },
		func(q *pc.TopupQuote) { q.Amount = "0.000000001" },
		func(q *pc.TopupQuote) { q.Address = "0x0000000000000000000000000000000000000000" },
		func(q *pc.TopupQuote) { q.Address = "0x123" },
		func(q *pc.TopupQuote) { q.ExpiresAt = now },
	} {
		quote := base
		mutate(&quote)
		if validQuote(quote, now) {
			t.Fatalf("accepted %+v", quote)
		}
	}
}

func TestFundingReply(t *testing.T) {
	req := pc.FundingRequest{TopupQuote: pc.TopupQuote{ID: "test", Asset: "USDT", Network: "BEP20", Amount: "7.0123", Address: "0x1111111111111111111111111111111111111111", ExpiresAt: time.Now().Add(10 * time.Minute)}}
	good := pc.FundingResult{Status: "processing", WithdrawalID: "wid", Fee: "0.01", Gross: "7.0223"}
	if !validFunding(req, good) {
		t.Fatal("rejected exact fee sum")
	}
	for _, result := range []pc.FundingResult{
		{Status: "processing", WithdrawalID: "wid", Fee: "0.01", Gross: "7.02"},
		{Status: "processing", WithdrawalID: "wid", Fee: "-0.01", Gross: "7.0023"},
		{Status: "credited", Fee: "0.01", Gross: "7.0223"},
		{Status: "blocked", Reason: "unsafe diagnostics"},
	} {
		if validFunding(req, result) {
			t.Errorf("invalid withdrawal accepted: %+v", result)
		}
	}
}
