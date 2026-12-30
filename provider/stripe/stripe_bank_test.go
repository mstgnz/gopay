package stripe

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
	"github.com/stripe/stripe-go/v82"
)

const (
	methodsPath = "/v1/payment_methods"
	intentsPath = "/v1/payment_intents"
	confirmPath = "/v1/payment_intents/pi_1/confirm"
	cancelPath  = "/v1/payment_intents/pi_1/cancel"
	refundsPath = "/v1/refunds"
)

func newBankProvider(t *testing.T) (*StripeProvider, *providertest.Bank) {
	t.Helper()
	bank := providertest.NewBank(t)
	p := NewProvider().Clone().(*StripeProvider)
	if err := p.Initialize(map[string]string{"secretKey": "sk_test_local", "environment": "sandbox"}); err != nil {
		t.Fatal(err)
	}
	p.client = stripe.NewClient("sk_test_local", stripe.WithBackends(stripe.NewBackendsWithConfig(&stripe.BackendConfig{
		URL: stripe.String(bank.URL), MaxNetworkRetries: stripe.Int64(0), LeveledLogger: &stripe.LeveledLogger{},
	})))
	return p, bank
}

func TestPaymentCreatesThenConfirmsAnIntent(t *testing.T) {
	providertest.RequireDB(t)
	ctx := context.Background()
	p, bank := newBankProvider(t)
	bank.On(http.MethodPost, methodsPath, `{"id":"pm_1"}`)
	bank.On(http.MethodPost, intentsPath, `{"id":"pi_1","status":"requires_confirmation"}`)
	bank.On(http.MethodPost, confirmPath, `{"id":"pi_1","amount":12345,"currency":"try","status":"succeeded","latest_charge":{"id":"ch_1"}}`)

	for secure, start := range map[string]func(context.Context, provider.PaymentRequest) (*provider.PaymentResponse, error){"automatic": p.CreatePayment, "any": p.Create3DPayment} {
		before := len(bank.Requests())
		res, err := start(ctx, providertest.PaymentRequest())
		if err != nil || !res.Success || res.Status != provider.StatusSuccessful || res.PaymentID != "pi_1" || res.TransactionID != "ch_1" || res.Amount != 123.45 || res.Currency != "TRY" {
			t.Fatalf("3D %s: %+v, %v", secure, res, err)
		}
		sent := bank.Requests()[before:]
		if len(sent) != 3 {
			t.Fatalf("3D %s: %d requests, want method, intent, confirm", secure, len(sent))
		}
		intent, confirm := sent[1].Form(t), sent[2].Form(t)
		if intent["amount"] != "12345" || intent["currency"] != "try" || intent["payment_method"] != "pm_1" || intent["metadata[reference_id]"] != "order-1" ||
			intent["payment_method_options[card][request_three_d_secure]"] != secure {
			t.Errorf("3D %s: intent %v", secure, intent)
		}
		if url := confirm["return_url"]; !strings.Contains(url, "/v1/callback/stripe?") || !strings.Contains(url, "tenantId=1") || strings.Contains(url, "shop.example") != (secure == "any") {
			t.Errorf("3D %s: return url %q", secure, url)
		}
	}
	if _, err := p.CreatePayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty payment was accepted")
	}
	if _, err := p.Create3DPayment(ctx, provider.PaymentRequest{}); err == nil {
		t.Error("an empty 3D payment was accepted")
	}
}

// Each of the three calls can be the one whose answer is lost.
func TestPaymentWithALostAnswerIsAnError(t *testing.T) {
	ctx := context.Background()
	for _, answered := range [][]string{{}, {methodsPath}, {methodsPath, intentsPath}} {
		p, bank := newBankProvider(t)
		for _, path := range answered {
			bank.On(http.MethodPost, path, map[string]string{methodsPath: `{"id":"pm_1"}`, intentsPath: `{"id":"pi_1"}`}[path])
		}
		bank.LostAnswers(t, "payment", func() error { _, err := p.CreatePayment(ctx, providertest.PaymentRequest()); return err })
		bank.LostAnswers(t, "3D payment", func() error { _, err := p.Create3DPayment(ctx, providertest.PaymentRequest()); return err })
	}
}

func TestIntentStatusIsMapped(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	for status, want := range map[string]provider.PaymentStatus{
		"succeeded": provider.StatusSuccessful, "requires_action": provider.StatusPending, "requires_confirmation": provider.StatusPending,
		"processing": provider.StatusProcessing, "requires_capture": provider.StatusProcessing, "canceled": provider.StatusCancelled,
		"requires_payment_method": provider.StatusFailed, "something_new": provider.StatusFailed,
	} {
		bank.Answer(`{"id":"pi_1","status":"` + status + `","next_action":{"redirect_to_url":{"url":"https://stripe.example/3d"}}}`)
		res, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: "pi_1"})
		if err != nil || res.Status != want || (res.RedirectURL != "") != (want == provider.StatusPending) {
			t.Errorf("%s: %+v, %v", status, res, err)
		}
	}
	if got := bank.Last(t); got.Method != http.MethodGet || got.Path != intentsPath+"/pi_1" {
		t.Errorf("status asked %s %s", got.Method, got.Path)
	}
	bank.LostAnswers(t, "status", func() error {
		_, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: "pi_1"})
		return err
	})

	bank.On(http.MethodPost, confirmPath, `{"id":"pi_1","status":"requires_payment_method"}`)
	res, err := p.Complete3DPayment(ctx, &provider.CallbackState{PaymentID: "pi_1"}, map[string]string{"redirect_status": "succeeded"})
	if err != nil || res.Success || res.Status != provider.StatusFailed {
		t.Errorf("the callback's own word was taken over Stripe's: %+v, %v", res, err)
	}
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
	cancel := provider.CancelRequest{PaymentID: "pi_1", Reason: "requested_by_customer"}
	refund := provider.RefundRequest{PaymentID: "pi_1", RefundAmount: 5.05, Reason: "requested_by_customer", Description: "one book"}

	bank.Answer(`{"id":"pi_1","status":"canceled"}`)
	if res, err := p.CancelPayment(ctx, cancel); err != nil || res.Status != provider.StatusCancelled {
		t.Errorf("cancel: %+v, %v", res, err)
	}
	if sent := bank.Last(t); sent.Path != cancelPath || sent.Form(t)["cancellation_reason"] != "requested_by_customer" {
		t.Errorf("cancel sent %s %s", sent.Path, sent.Body)
	}
	bank.Answer(`{"id":"re_1","amount":505}`)
	if res, err := p.RefundPayment(ctx, refund); err != nil || !res.Success || res.RefundID != "re_1" || res.RefundAmount != 5.05 {
		t.Errorf("refund: %+v, %v", res, err)
	}
	if form := bank.Last(t).Form(t); bank.Last(t).Path != refundsPath || form["payment_intent"] != "pi_1" || form["amount"] != "505" || form["metadata[description]"] != "one book" {
		t.Errorf("refund sent %v", form)
	}
	bank.LostAnswers(t, "cancel", func() error { _, err := p.CancelPayment(ctx, cancel); return err })
	bank.LostAnswers(t, "refund", func() error { _, err := p.RefundPayment(ctx, refund); return err })
	bank.NothingSent(t, "cancel without id", func() error { _, err := p.CancelPayment(ctx, provider.CancelRequest{}); return err })
	bank.NothingSent(t, "refund without id", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{}); return err })
}
