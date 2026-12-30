package papara

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func newBankProvider(t *testing.T) (*PaparaProvider, *providertest.Bank) {
	t.Helper()
	bank := providertest.NewBank(t)
	p := NewProvider().Clone().(*PaparaProvider)
	if err := p.Initialize(map[string]string{"apiKey": "api-key", "environment": "sandbox"}); err != nil {
		t.Fatal(err)
	}
	p.baseURL, p.httpClient = bank.URL, bank.Client()
	return p, bank
}

func TestStartSendsThePayerToPapara(t *testing.T) {
	providertest.RequireDB(t)
	ctx := context.Background()
	p, bank := newBankProvider(t)
	bank.Answer(`{"succeeded":true,"data":{"id":"P1","amount":123.45,"currency":"TRY","status":"PENDING","paymentUrl":"https://papara.example/pay"}}`)
	for _, start := range []func(context.Context, provider.PaymentRequest) (*provider.PaymentResponse, error){p.CreatePayment, p.Create3DPayment} {
		res, err := start(ctx, providertest.PaymentRequest())
		if err != nil || !res.Success || res.Status != provider.StatusPending || res.PaymentID != "P1" || res.RedirectURL != "https://papara.example/pay" {
			t.Fatalf("start: %+v, %v", res, err)
		}
		sent := bank.Last(t)
		if body := sent.JSON(t); sent.Path != endpointPayment || sent.Header.Get("ApiKey") != "api-key" || body["amount"] != 123.45 || body["referenceId"] != "order-1" ||
			!strings.Contains(body["redirectUrl"].(string), "tenantId=1") || !strings.Contains(body["notificationUrl"].(string), "/v1/webhooks/papara?tenantId=1") {
			t.Errorf("sent %s %v", sent.Path, body)
		}
	}
	bank.Answer(`{"succeeded":false,"error":{"code":"997","message":"closed"}}`)
	if res, err := p.CreatePayment(ctx, providertest.PaymentRequest()); err != nil || res.Success || res.Status != provider.StatusFailed || res.ErrorCode != "997" || res.Message != "closed" {
		t.Errorf("refused start: %+v, %v", res, err)
	}
	bank.LostAnswers(t, "start", func() error { _, err := p.CreatePayment(ctx, providertest.PaymentRequest()); return err })
	if _, err := p.CreatePayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty payment was accepted")
	}
	if _, err := p.Create3DPayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty 3D payment was accepted")
	}
}

// The payer can post anything to the callback, so its result comes from Papara's own record.
func TestCallbackAsksPaparaForTheResult(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	bank.Answer(`{"succeeded":true,"data":{"id":"P1","amount":10,"status":"FAILED"}}`)
	res, err := p.Complete3DPayment(ctx, &provider.CallbackState{PaymentID: "P1"}, map[string]string{"status": "COMPLETED"})
	if err != nil || res.Status != provider.StatusFailed {
		t.Errorf("callback: %+v, %v", res, err)
	}
	if got := bank.Last(t); got.Method != http.MethodGet || got.Path != "/payments" || got.Query.Get("id") != "P1" {
		t.Errorf("asked %s %s?%s", got.Method, got.Path, got.Query.Encode())
	}
	if _, err := p.Complete3DPayment(ctx, &provider.CallbackState{}, nil); err == nil {
		t.Error("a callback without a payment id was completed")
	}
	if _, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{}); err == nil {
		t.Error("a status without a payment id was answered")
	}
	bank.LostAnswers(t, "status", func() error {
		_, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: "P1"})
		return err
	})
}

func TestCancelRefundsTheWholePayment(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	cancel := provider.CancelRequest{PaymentID: "P1", Reason: "customer"}
	bank.On(http.MethodGet, "/payments", `{"succeeded":true,"data":{"id":"P1","amount":55.5,"currency":"TRY","status":"COMPLETED"}}`)
	bank.On(http.MethodPut, "/payments", `{"succeeded":true,"data":{"id":"R1","paymentId":"P1","amount":55.5,"status":"REFUNDED"}}`)
	res, err := p.CancelPayment(ctx, cancel)
	if err != nil || !res.Success || res.Status != provider.StatusCancelled || res.PaymentID != "P1" || res.Amount != 55.5 || res.Currency != "TRY" {
		t.Errorf("cancel: %+v, %v", res, err)
	}
	if sent := bank.Last(t); sent.Method != http.MethodPut || sent.JSON(t)["amount"] != 55.5 {
		t.Errorf("cancel sent %s %s", sent.Method, sent.Body)
	}

	bank.On(http.MethodPut, "/payments", `{"succeeded":false,"error":{"code":"105","message":"balance"}}`)
	if res, err := p.CancelPayment(ctx, cancel); err != nil || res.Success || res.ErrorCode != "105" || res.Message != "balance" {
		t.Errorf("refused cancel: %+v, %v", res, err)
	}

	// The lookup answers, the refund's own answer is lost: the money may have moved.
	bank.On(http.MethodPut, "/payments", `<html>`)
	if _, err := p.CancelPayment(ctx, cancel); err == nil || errors.Is(err, provider.ErrNotSent) || errors.Is(err, provider.ErrProviderUnreachable) {
		t.Errorf("cancel with a lost refund answer: err = %v, want an unknown outcome", err)
	}

	// The lookup before the refund failed: nothing that moves money was sent.
	bank.On(http.MethodGet, "/payments", `<html>`)
	before := len(bank.Requests())
	if _, err := p.CancelPayment(ctx, cancel); !errors.Is(err, provider.ErrNotSent) {
		t.Errorf("cancel without the payment's amount: err = %v, want ErrNotSent", err)
	}
	for _, r := range bank.Requests()[before:] {
		if r.Method == http.MethodPut {
			t.Error("the refund was sent although the lookup failed")
		}
	}
}

func TestRefund(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	refund := provider.RefundRequest{PaymentID: "P1", RefundAmount: 5, Description: "one book", ConversationID: "c1", Currency: "TRY"}
	bank.Answer(`{"succeeded":true,"data":{"id":"R1","paymentId":"P1","amount":5,"status":"REFUNDED"}}`)
	if res, err := p.RefundPayment(ctx, refund); err != nil || !res.Success || res.RefundID != "R1" || res.PaymentID != "P1" || res.RefundAmount != 5 {
		t.Errorf("refund: %+v, %v", res, err)
	}
	if body := bank.Last(t).JSON(t); body["amount"] != 5.0 || body["description"] != "one book" || body["referenceId"] != "c1" || body["currency"] != "TRY" {
		t.Errorf("refund sent %v", body)
	}
	bank.Answer(`{"succeeded":false,"error":{"code":"105","message":"balance"}}`)
	if res, err := p.RefundPayment(ctx, refund); err != nil || res.Success || res.ErrorCode != "105" || res.Message != "balance" {
		t.Errorf("refused refund: %+v, %v", res, err)
	}
	bank.LostAnswers(t, "refund", func() error { _, err := p.RefundPayment(ctx, refund); return err })
	bank.NothingSent(t, "refund without id", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{}); return err })
}

func TestWebhookCountsOnlyWhenSigned(t *testing.T) {
	ctx := context.Background()
	p, _ := newBankProvider(t)
	payload := `{"id":"P1","amount":10}`
	signed := map[string]string{"X-Papara-Signature": p.generateWebhookSignature(payload)}
	if ok, data, err := p.ValidateWebhook(ctx, map[string]string{"payload": payload}, signed); !ok || err != nil || data["id"] != "P1" || data["amount"] != "10" {
		t.Errorf("signed webhook: %v, %v, %v", ok, data, err)
	}
	for name, call := range map[string][2]map[string]string{
		"no signature":    {{"payload": payload}, {}},
		"no payload":      {{}, signed},
		"changed payload": {{"payload": `{"id":"P2"}`}, signed},
		"not JSON":        {{"payload": "x"}, {"X-Papara-Signature": p.generateWebhookSignature("x")}},
	} {
		if ok, _, err := p.ValidateWebhook(ctx, call[0], call[1]); ok || err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAccountLookups(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	for name, tc := range map[string]struct {
		path string
		call func() (bool, error)
	}{
		"account number": {endpointAccount + "/validate/account-number", func() (bool, error) {
			r, err := p.ValidateAccountNumber(ctx, "1")
			return err == nil && r.Succeeded, err
		}},
		"phone": {"/validation/phoneNumber", func() (bool, error) {
			r, err := p.ValidatePhoneNumber(ctx, "1")
			return err == nil && r.Succeeded, err
		}},
		"national id": {"/validation/tckn", func() (bool, error) {
			r, err := p.ValidateTCKN(ctx, "1")
			return err == nil && r.Succeeded, err
		}},
		"account": {endpointAccount, func() (bool, error) {
			r, err := p.GetAccountInfo(ctx)
			return err == nil && r.Succeeded, err
		}},
	} {
		bank.Answer(`{"succeeded":true}`)
		if ok, err := tc.call(); !ok || err != nil {
			t.Errorf("%s: %v, %v", name, ok, err)
		}
		if got := bank.Last(t).Path; got != tc.path {
			t.Errorf("%s asked %s, want %s", name, got, tc.path)
		}
		bank.LostAnswers(t, name, func() error { _, err := tc.call(); return err })
	}
}
