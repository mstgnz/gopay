package ozanpay

import (
	"context"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func newBankProvider(t *testing.T) (*OzanPayProvider, *providertest.Bank) {
	t.Helper()
	bank := providertest.NewBank(t)
	p := NewProvider().Clone().(*OzanPayProvider)
	if err := p.Initialize(map[string]string{"apiKey": "api-key", "secretKey": "secret", "providerKey": "provider-key", "environment": "sandbox"}); err != nil {
		t.Fatal(err)
	}
	p.baseURL, p.httpClient = bank.URL, bank.Client()
	return p, bank
}

func TestStart(t *testing.T) {
	providertest.RequireDB(t)
	ctx := context.Background()
	p, bank := newBankProvider(t)
	request := providertest.PaymentRequest()
	request.Items = append(request.Items, provider.Item{Name: "Pen", Price: 1, Quantity: 1})
	bank.Answer(`{"id":"P1","transactionId":"T1","amount":12345,"currency":"TRY","status":"WAITING","redirectUrl":"https://ozan.example/3d"}`)
	for want3D, start := range map[bool]func(context.Context, provider.PaymentRequest) (*provider.PaymentResponse, error){false: p.CreatePayment, true: p.Create3DPayment} {
		res, err := start(ctx, request)
		if err != nil || res.Status != provider.StatusPending || res.PaymentID != "P1" || res.TransactionID != "T1" || res.Amount != 123.45 || res.RedirectURL != "https://ozan.example/3d" {
			t.Fatalf("3D %v: %+v, %v", want3D, res, err)
		}
		body := bank.Last(t).JSON(t)
		items := body["basketItems"].([]any)
		if body["is3d"] != want3D || body["amount"] != 12345.0 || body["customerUserAgent"] != "test-agent" || len(items) != 2 ||
			items[0].(map[string]any)["category"] != "Books" || items[1].(map[string]any)["category"] != "General" {
			t.Errorf("3D %v sent %v", want3D, body)
		}
		if url, ok := body["returnUrl"].(string); ok != want3D || ok && !strings.Contains(url, "originalCallbackUrl=https://shop.example/return&tenantId=1") {
			t.Errorf("3D %v: return url %q", want3D, url)
		}
	}

	for answer, want := range map[string]provider.PaymentStatus{
		`{"status":"DECLINED","code":"51","message":"no limit"}`: provider.StatusFailed,
		`{"status":"CANCELLED"}`:                                 provider.StatusCancelled,
		`{"status":"REFUNDED"}`:                                  provider.StatusRefunded,
		`{"status":"LATER"}`:                                     provider.StatusPending,
	} {
		bank.Answer(answer)
		if res, err := p.CreatePayment(ctx, request); err != nil || res.Success || res.Status != want {
			t.Errorf("%s: %+v, %v", answer, res, err)
		}
	}
	bank.LostAnswers(t, "start", func() error { _, err := p.CreatePayment(ctx, request); return err })
	if _, err := p.CreatePayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty payment was accepted")
	}
	if _, err := p.Create3DPayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty 3D payment was accepted")
	}
}

// The payer can post anything to the callback, so its result comes from OzanPay's own record.
func TestCallbackAsksOzanPayForTheResult(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	bank.Answer(`{"id":"P1","status":"FAILED"}`)
	res, err := p.Complete3DPayment(ctx, &provider.CallbackState{PaymentID: "P1"}, map[string]string{"status": "APPROVED"})
	if err != nil || res.Success || res.Status != provider.StatusFailed {
		t.Errorf("callback: %+v, %v", res, err)
	}
	if sent := bank.Last(t); sent.Path != endpointStatus || sent.JSON(t)["transactionId"] != "P1" {
		t.Errorf("asked %s %s", sent.Path, sent.Body)
	}
	bank.LostAnswers(t, "status", func() error {
		_, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: "P1"})
		return err
	})
	if _, err := p.Complete3DPayment(ctx, &provider.CallbackState{}, nil); err == nil {
		t.Error("a callback without a payment id was completed")
	}
}

func TestCancelAndRefund(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	cancel, refund := provider.CancelRequest{PaymentID: "P1"}, provider.RefundRequest{PaymentID: "P1", RefundAmount: 5.05, Currency: "TRY"}

	bank.Answer(`{"status":"APPROVED","transactionId":"R1"}`)
	if res, err := p.CancelPayment(ctx, cancel); err != nil || !res.Success || res.Status != provider.StatusCancelled || res.PaymentID != "P1" {
		t.Errorf("cancel: %+v, %v", res, err)
	}
	if sent := bank.Last(t); sent.Path != endpointCancel || sent.JSON(t)["transactionId"] != "P1" {
		t.Errorf("cancel sent %s %s", sent.Path, sent.Body)
	}
	if res, err := p.RefundPayment(ctx, refund); err != nil || !res.Success || res.RefundID != "R1" || res.RefundAmount != 5.05 {
		t.Errorf("refund: %+v, %v", res, err)
	}
	if sent := bank.Last(t); sent.Path != endpointRefund || sent.JSON(t)["amount"] != 505.0 {
		t.Errorf("refund sent %s %s", sent.Path, sent.Body)
	}
	for _, tc := range []struct{ answer, code, cancel, refund string }{
		{`{"status":"DECLINED","code":"9","message":"closed"}`, "9", "closed", "closed"},
		{`{"status":"DECLINED"}`, "", "Cancellation failed", "Refund failed"},
	} {
		bank.Answer(tc.answer)
		if res, err := p.CancelPayment(ctx, cancel); err != nil || res.Success || res.ErrorCode != tc.code || res.Message != tc.cancel {
			t.Errorf("refused cancel %s: %+v, %v", tc.answer, res, err)
		}
		if res, err := p.RefundPayment(ctx, refund); err != nil || res.Success || res.ErrorCode != tc.code || res.Message != tc.refund {
			t.Errorf("refused refund %s: %+v, %v", tc.answer, res, err)
		}
	}
	bank.LostAnswers(t, "cancel", func() error { _, err := p.CancelPayment(ctx, cancel); return err })
	bank.LostAnswers(t, "refund", func() error { _, err := p.RefundPayment(ctx, refund); return err })
	bank.NothingSent(t, "cancel without id", func() error { _, err := p.CancelPayment(ctx, provider.CancelRequest{}); return err })
	bank.NothingSent(t, "refund without id", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{}); return err })
}

func TestWebhookNeedsEverySignedField(t *testing.T) {
	p, _ := newBankProvider(t)
	full := map[string]string{"checksum": "x", "referenceNo": "1", "amount": "1", "currency": "TRY", "status": "APPROVED", "message": "", "code": ""}
	for missing := range full {
		data := map[string]string{}
		for k, v := range full {
			if k != missing {
				data[k] = v
			}
		}
		if ok, _, err := p.ValidateWebhook(context.Background(), data, nil); ok || err == nil || !strings.Contains(err.Error(), "missing "+missing) {
			t.Errorf("without %s: %v, %v", missing, ok, err)
		}
	}
}
