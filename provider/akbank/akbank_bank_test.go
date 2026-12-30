package akbank

import (
	"context"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func newBankProvider(t *testing.T) (*AkbankProvider, *providertest.Bank) {
	t.Helper()
	bank := providertest.NewBank(t)
	p := NewProvider().Clone().(*AkbankProvider)
	if err := p.Initialize(tenantConfig("1")); err != nil {
		t.Fatal(err)
	}
	p.baseURL, p.httpClient = bank.URL, bank.Client()
	return p, bank
}

func TestPaymentIsSentSignedAndMapped(t *testing.T) {
	providertest.RequireDB(t)
	ctx := context.Background()
	p, bank := newBankProvider(t)
	bank.Answer(`{"respCode":"0000","transactionId":"T1","orderId":"O0","order":{"orderId":"O1"}}`)

	for want, start := range map[string]func(context.Context, provider.PaymentRequest) (*provider.PaymentResponse, error){
		txnCodeSale: p.CreatePayment, txnCode3D: p.Create3DPayment,
	} {
		res, err := start(ctx, providertest.PaymentRequest())
		if err != nil || !res.Success || res.Status != provider.StatusSuccessful || res.PaymentID != "T1" || res.OrderID != "O1" {
			t.Fatalf("txn %s: %+v, %v", want, res, err)
		}
		sent := bank.Last(t)
		if got := sent.Header.Get("auth-hash"); got != p.generateAuthHash(string(sent.Body)) {
			t.Errorf("auth-hash %q does not sign the body sent", got)
		}
		body := sent.JSON(t)
		trx, card, customer := body["transaction"].(map[string]any), body["card"].(map[string]any), body["customer"].(map[string]any)
		if body["txnCode"] != want || trx["amount"] != 12345.0 || trx["installCount"] != 3.0 || card["expireDate"] != "1230" || customer["ipAddress"] != "203.0.113.7" {
			t.Errorf("txn %s sent %v", want, body)
		}
	}

	single := providertest.PaymentRequest()
	single.InstallmentCount, single.ClientIP = 0, ""
	if _, err := p.CreatePayment(ctx, single); err != nil {
		t.Fatal(err)
	}
	body := bank.Last(t).JSON(t)
	if n := body["transaction"].(map[string]any)["installCount"]; n != 1.0 {
		t.Errorf("a single payment is sent with %v instalments", n)
	}

	for answer, message := range map[string]string{
		`{"respCode":"51","respText":"no limit"}`: "no limit",
		`{"respCode":"51"}`:                       "Payment failed",
	} {
		bank.Answer(answer)
		res, err := p.CreatePayment(ctx, single)
		if err != nil || res.Success || res.Status != provider.StatusFailed || res.ErrorCode != "51" || res.Message != message {
			t.Errorf("%s: %+v, %v", answer, res, err)
		}
	}
	bank.LostAnswers(t, "payment", func() error { _, err := p.CreatePayment(ctx, single); return err })
}

func TestCancelAndRefundTargetTheOriginalOrder(t *testing.T) {
	ctx := context.Background()
	paymentID := providertest.LogRow(t, "akbank", `{"providerRequest":{"order":{"orderId":"O-9"}}}`)
	p, bank := newBankProvider(t)
	refund := provider.RefundRequest{PaymentID: paymentID, RefundAmount: 40.1}

	bank.Answer(`{"respCode":"00","transactionId":"R1"}`)
	if res, err := p.CancelPayment(ctx, provider.CancelRequest{PaymentID: paymentID}); err != nil || !res.Success {
		t.Errorf("cancel: %+v, %v", res, err)
	}
	if body := bank.Last(t).JSON(t); body["txnCode"] != txnCodeCancel || body["order"].(map[string]any)["orderId"] != "O-9" {
		t.Errorf("cancel sent %v", body)
	}
	if res, err := p.RefundPayment(ctx, refund); err != nil || !res.Success || res.RefundID != "R1" || res.RefundAmount != 40.1 {
		t.Errorf("refund: %+v, %v", res, err)
	}
	body := bank.Last(t).JSON(t)
	if body["txnCode"] != txnCodeRefund || body["order"].(map[string]any)["orderId"] != "O-9" || body["transaction"].(map[string]any)["amount"] != 4010.0 {
		t.Errorf("refund sent %v", body)
	}

	bank.Answer(`{"respCode":"12","respText":"not refundable"}`)
	if res, err := p.RefundPayment(ctx, refund); err != nil || res.Success || res.ErrorCode != "12" || res.Message != "not refundable" {
		t.Errorf("refused refund: %+v, %v", res, err)
	}

	bank.LostAnswers(t, "cancel", func() error { _, err := p.CancelPayment(ctx, provider.CancelRequest{PaymentID: paymentID}); return err })
	bank.LostAnswers(t, "refund", func() error { _, err := p.RefundPayment(ctx, refund); return err })
	bank.NothingSent(t, "cancel without id", func() error { _, err := p.CancelPayment(ctx, provider.CancelRequest{}); return err })
	bank.NothingSent(t, "refund without id", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{RefundAmount: 1}); return err })
	bank.NothingSent(t, "refund of nothing", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{PaymentID: paymentID}); return err })
	bank.NothingSent(t, "cancel of an unknown payment", func() error { _, err := p.CancelPayment(ctx, provider.CancelRequest{PaymentID: "unknown"}); return err })
}

// Akbank has no 3D completion and no status inquiry yet; both must fail rather than report a result.
func TestUnsupportedCallsReportNoResult(t *testing.T) {
	ctx := context.Background()
	p, _ := newBankProvider(t)
	if res, err := p.Complete3DPayment(ctx, &provider.CallbackState{}, nil); err == nil {
		t.Errorf("3D completion answered %+v", res)
	}
	if res, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: "x"}); err == nil {
		t.Errorf("status answered %+v", res)
	}
	if _, err := p.CreatePayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty payment was accepted")
	}
	if _, err := p.Create3DPayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty 3D payment was accepted")
	}
}
