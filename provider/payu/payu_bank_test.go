package payu

import (
	"context"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func newBankProvider(t *testing.T) (*PayUProvider, *providertest.Bank) {
	t.Helper()
	bank := providertest.NewBank(t)
	p := NewProvider().Clone().(*PayUProvider)
	if err := p.Initialize(map[string]string{"merchantId": "M1", "secretKey": "secret", "environment": "sandbox"}); err != nil {
		t.Fatal(err)
	}
	p.baseURL, p.httpClient = bank.URL, bank.Client()
	return p, bank
}

func TestStartReachesItsEndpoint(t *testing.T) {
	providertest.RequireDB(t)
	ctx := context.Background()
	p, bank := newBankProvider(t)
	bank.Answer(`{"status":"PENDING","paymentId":"P1","amount":123.45,"currency":"TRY","redirectUrl":"https://payu.example/3d"}`)
	for path, start := range map[string]func(context.Context, provider.PaymentRequest) (*provider.PaymentResponse, error){
		endpointPayment: p.CreatePayment, endpointPayment3D: p.Create3DPayment,
	} {
		res, err := start(ctx, providertest.PaymentRequest())
		if err != nil || !res.Success || res.Status != provider.StatusPending || res.PaymentID != "P1" || res.RedirectURL != "https://payu.example/3d" {
			t.Fatalf("%s: %+v, %v", path, res, err)
		}
		sent := bank.Last(t)
		body := sent.JSON(t)
		if sent.Path != path || sent.Header.Get("Authorization") != "Bearer secret" || body["amount"] != "123.45" || body["orderId"] != "order-1" ||
			body["billingAddress"].(map[string]any)["city"] != "Istanbul" || body["customer"].(map[string]any)["phone"] != "5550001122" {
			t.Errorf("sent %s %v", sent.Path, body)
		}
		if url, is3D := body["successUrl"].(string); is3D != (path == endpointPayment3D) || is3D && !strings.Contains(url, "tenantId=1") {
			t.Errorf("%s: return url %q", path, url)
		}
	}
	request := providertest.PaymentRequest()
	bank.Answer(`{"status":"FAILED","errorCode":"51","errorMessage":"no limit"}`)
	if res, err := p.CreatePayment(ctx, request); err != nil || res.Success || res.Status != provider.StatusFailed || res.ErrorCode != "51" || res.Message != "no limit" {
		t.Errorf("declined: %+v, %v", res, err)
	}
	bank.LostAnswers(t, "start", func() error { _, err := p.CreatePayment(ctx, request); return err })
	if _, err := p.CreatePayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty payment was accepted")
	}
	if _, err := p.Create3DPayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty 3D payment was accepted")
	}
}

func TestComplete3DAndStatus(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	state := &provider.CallbackState{PaymentID: "P1", ConversationID: "c1"}
	bank.Answer(`{"status":"SUCCESS","paymentId":"P1","transactionId":"T1","amount":10}`)
	if res, err := p.Complete3DPayment(ctx, state, map[string]string{"md": "x"}); err != nil || !res.Success || res.Status != provider.StatusSuccessful || res.TransactionID != "T1" {
		t.Errorf("3D completion: %+v, %v", res, err)
	}
	if sent := bank.Last(t); sent.Path != endpointComplete3D || sent.JSON(t)["paymentId"] != "P1" || sent.JSON(t)["md"] != "x" || sent.JSON(t)["signature"] == "" {
		t.Errorf("3D completion sent %s %s", sent.Path, sent.Body)
	}
	if res, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: "P1"}); err != nil || res.Status != provider.StatusSuccessful {
		t.Errorf("status: %+v, %v", res, err)
	}
	if got := bank.Last(t).Path; got != "/api/payment/P1" {
		t.Errorf("status asked %s", got)
	}
	bank.LostAnswers(t, "3D completion", func() error { _, err := p.Complete3DPayment(ctx, state, nil); return err })
	bank.LostAnswers(t, "status", func() error {
		_, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: "P1"})
		return err
	})
	if _, err := p.Complete3DPayment(ctx, &provider.CallbackState{}, nil); err == nil {
		t.Error("a callback without a payment id was completed")
	}
	if _, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{}); err == nil {
		t.Error("a status without a payment id was answered")
	}
}

func TestCancelAndRefund(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	cancel := provider.CancelRequest{PaymentID: "P1", Reason: "customer"}
	refund := provider.RefundRequest{PaymentID: "P1", RefundAmount: 5.05, ConversationID: "c1", Currency: "TRY"}

	bank.Answer(`{"status":"CANCELLED","paymentId":"P1"}`)
	if res, err := p.CancelPayment(ctx, cancel); err != nil || res.Status != provider.StatusCancelled || res.PaymentID != "P1" {
		t.Errorf("cancel: %+v, %v", res, err)
	}
	if sent := bank.Last(t); sent.Path != endpointCancel || sent.JSON(t)["paymentId"] != "P1" {
		t.Errorf("cancel sent %s %s", sent.Path, sent.Body)
	}
	bank.Answer(`{"status":"SUCCESS","refundId":"R1","paymentId":"P1","amount":5.05}`)
	if res, err := p.RefundPayment(ctx, refund); err != nil || !res.Success || res.RefundID != "R1" || res.RefundAmount != 5.05 {
		t.Errorf("refund: %+v, %v", res, err)
	}
	if body := bank.Last(t).JSON(t); body["amount"] != "5.05" || body["conversationId"] != "c1" || body["currency"] != "TRY" {
		t.Errorf("refund sent %v", body)
	}
	bank.Answer(`{"status":"FAILED","errorCode":"9","errorMessage":"too much"}`)
	if res, err := p.RefundPayment(ctx, refund); err != nil || res.Success || res.ErrorCode != "9" || res.Message != "too much" {
		t.Errorf("refused refund: %+v, %v", res, err)
	}
	bank.LostAnswers(t, "cancel", func() error { _, err := p.CancelPayment(ctx, cancel); return err })
	bank.LostAnswers(t, "refund", func() error { _, err := p.RefundPayment(ctx, refund); return err })
	bank.NothingSent(t, "cancel without id", func() error { _, err := p.CancelPayment(ctx, provider.CancelRequest{}); return err })
	bank.NothingSent(t, "refund without id", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{}); return err })
}
