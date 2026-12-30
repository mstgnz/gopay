package paytr

import (
	"context"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func newBankProvider(t *testing.T) (*PayTRProvider, *providertest.Bank) {
	t.Helper()
	bank := providertest.NewBank(t)
	p := NewProvider().Clone().(*PayTRProvider)
	if err := p.Initialize(map[string]string{"merchantId": "M1", "merchantKey": "key", "merchantSalt": "salt", "environment": "sandbox"}); err != nil {
		t.Fatal(err)
	}
	p.baseURL, p.httpClient = bank.URL, bank.Client()
	return p, bank
}

func TestStartReturnsTheIFrame(t *testing.T) {
	providertest.RequireDB(t)
	ctx := context.Background()
	p, bank := newBankProvider(t)
	bank.Answer(`{"status":"success","token":"TOKEN"}`)
	for _, start := range []func(context.Context, provider.PaymentRequest) (*provider.PaymentResponse, error){p.CreatePayment, p.Create3DPayment} {
		res, err := start(ctx, providertest.PaymentRequest())
		if err != nil || !res.Success || res.Status != provider.StatusPending || res.PaymentID != "order-1" || !strings.HasSuffix(res.RedirectURL, "/TOKEN") {
			t.Fatalf("start: %+v, %v", res, err)
		}
	}
	form := bank.Last(t).Form(t)
	for key, want := range map[string]string{
		"merchant_oid": "order-1", "payment_amount": "12345", "currency": "TL", "installment_count": "3", "test_mode": "1",
		"user_address": "Street 1, Istanbul, TR", "user_ip": "203.0.113.7",
	} {
		if form[key] != want {
			t.Errorf("%s = %q, want %q", key, form[key], want)
		}
	}
	if form["paytr_token"] != p.generateTokenHash(form) {
		t.Error("paytr_token does not sign the form sent")
	}
	if ok, fail := form["merchant_ok_url"], form["merchant_fail_url"]; !strings.Contains(ok, "status=success&tenantId=1") || !strings.Contains(fail, "status=fail&tenantId=1") {
		t.Errorf("return urls %q, %q", ok, fail)
	}

	request := providertest.PaymentRequest()
	request.ID, request.CallbackURL = "", ""
	if res, err := p.CreatePayment(ctx, request); err != nil || res.PaymentID == "" {
		t.Errorf("payment without an id: %+v, %v", res, err)
	}
	if got := bank.Last(t).Form(t)["merchant_ok_url"]; !strings.HasSuffix(got, "/v1/callback/paytr?status=success&tenantId=1") {
		t.Errorf("return url without the shop's own: %q", got)
	}
	bank.Answer(`{"status":"failed","reason":"closed"}`)
	if res, err := p.CreatePayment(ctx, request); err != nil || res.Success || res.Status != provider.StatusFailed || res.Message != "closed" {
		t.Errorf("refused start: %+v, %v", res, err)
	}
	bank.LostAnswers(t, "start", func() error { _, err := p.CreatePayment(ctx, request); return err })
	if _, err := p.CreatePayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty payment was accepted")
	}
	if _, err := p.Create3DPayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty 3D payment was accepted")
	}
}

// The payer can post anything to the callback, so its result comes from PayTR's own record.
func TestCallbackAsksPayTRForTheResult(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	bank.Answer(`{"status":"failed","payment_amount":"1050","currency":"TL","failed_reason_code":"6","failed_reason_msg":"abandoned"}`)
	res, err := p.Complete3DPayment(ctx, &provider.CallbackState{PaymentID: "order-1"}, map[string]string{"status": "success"})
	if err != nil || res.Success || res.Status != provider.StatusFailed || res.Amount != 10.5 || res.ErrorCode != "6" || res.Message != "abandoned" {
		t.Errorf("callback: %+v, %v", res, err)
	}
	if form := bank.Last(t).Form(t); form["merchant_oid"] != "order-1" || form["paytr_token"] != p.generateStatusQueryHash("order-1") {
		t.Errorf("status request %v", form)
	}
	bank.Answer(`{"status":"odd"}`)
	if res, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: "order-1"}); err != nil || res.Success {
		t.Errorf("an unknown status: %+v, %v", res, err)
	}
	if _, err := p.Complete3DPayment(ctx, &provider.CallbackState{}, nil); err == nil {
		t.Error("a callback without a payment id was completed")
	}
	if _, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{}); err == nil {
		t.Error("a status without a payment id was answered")
	}
	bank.LostAnswers(t, "status", func() error {
		_, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: "order-1"})
		return err
	})
}

func TestRefund(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	refund := provider.RefundRequest{PaymentID: "order-1", RefundAmount: 5.05, Reason: "one book"}
	bank.Answer(`{"status":"success","ref_id":"R1"}`)
	if res, err := p.RefundPayment(ctx, refund); err != nil || !res.Success || res.RefundID != "R1" || res.RefundAmount != 5.05 {
		t.Errorf("refund: %+v, %v", res, err)
	}
	if form := bank.Last(t).Form(t); form["return_amount"] != "505" || form["reason"] != "one book" || form["paytr_token"] != p.generateRefundHash("order-1", 505) {
		t.Errorf("refund sent %v", form)
	}
	for _, answer := range []string{`{"status":"error","err_no":"003","reason":"too much"}`, `{"status":"success","err_no":"003","reason":"too much"}`} {
		bank.Answer(answer)
		if res, err := p.RefundPayment(ctx, refund); err != nil || res.Success || res.ErrorCode != "003" || res.Message != "too much" {
			t.Errorf("%s: %+v, %v", answer, res, err)
		}
	}
	bank.LostAnswers(t, "refund", func() error { _, err := p.RefundPayment(ctx, refund); return err })
	bank.NothingSent(t, "refund without id", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{RefundAmount: 1}); return err })
	bank.NothingSent(t, "refund of nothing", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{PaymentID: "x"}); return err })
	bank.NothingSent(t, "cancel, which PayTR does not have", func() error {
		_, err := p.CancelPayment(ctx, provider.CancelRequest{PaymentID: "order-1"})
		return err
	})
}
