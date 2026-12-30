package ziraat

import (
	"context"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func newBankProvider(t *testing.T) (*ZiraatProvider, *providertest.Bank) {
	t.Helper()
	bank := providertest.NewBank(t)
	p := NewProvider().Clone().(*ZiraatProvider)
	if err := p.Initialize(tenantConfig("1")); err != nil {
		t.Fatal(err)
	}
	p.baseURL, p.httpClient = bank.URL, bank.Client()
	return p, bank
}

func TestStartReturnsASignedFormAndSendsNothing(t *testing.T) {
	providertest.RequireDB(t)
	p, bank := newBankProvider(t)
	res, err := p.CreatePayment(context.Background(), providertest.PaymentRequest())
	if err != nil || res.Status != provider.StatusPending || res.PaymentID == "" {
		t.Fatalf("start: %+v, %v", res, err)
	}
	form := res.ProviderResponse.(map[string]string)
	want, err := p.calculate3DHash(form)
	if err != nil || form["hash"] != want {
		t.Errorf("hash %q, want %q (%v)", form["hash"], want, err)
	}
	if form["amount"] != "123.45" || form["Instalment"] != "3" || form["Ecom_Payment_Card_ExpDate_Year"] != "30" {
		t.Errorf("form %v", form)
	}
	if !strings.Contains(res.HTML, p.threeDPostURL) || !strings.Contains(res.HTML, want) {
		t.Error("the page does not post the signed form to the bank")
	}
	if n := len(bank.Requests()); n != 0 {
		t.Errorf("%d requests sent; the payer's browser posts the form", n)
	}
	if _, err := p.CreatePayment(context.Background(), provider.PaymentRequest{}); err == nil {
		t.Error("an empty payment was accepted")
	}
}

func TestCallbackVerdicts(t *testing.T) {
	providertest.RequireDB(t)
	p, _ := newBankProvider(t)
	state := &provider.CallbackState{Amount: 10, Currency: "TRY", OriginalCallback: "https://shop.example/return"}
	if res, err := p.Complete3DPayment(context.Background(), state, nil); err == nil {
		t.Errorf("an empty callback answered %+v", res)
	}
	for _, tc := range []struct {
		name          string
		data          map[string]string
		status        provider.PaymentStatus
		code, message string
	}{
		{"approved", map[string]string{"Response": "Approved", "ProcReturnCode": "00"}, provider.StatusSuccessful, "", "3D payment completed successfully"},
		{"approved with a refusal code", map[string]string{"Response": "Approved", "ProcReturnCode": "05"}, provider.StatusFailed, "05", "3D payment failed"},
		{"declined", map[string]string{"Response": "Declined", "ErrorCode": "E1", "ErrMsg": "no limit"}, provider.StatusFailed, "E1", "no limit"},
		{"declined without a code", map[string]string{"Response": "Declined"}, provider.StatusFailed, "Declined", "3D payment failed"},
		{"fail url with the bank's code", map[string]string{"status": "FAILED", "ErrorCode": "E2", "ErrMsg": "3D failed"}, provider.StatusFailed, "E2", "3D failed"},
		{"fail url with a return code", map[string]string{"status": "FAILED", "ProcReturnCode": "99"}, provider.StatusFailed, "99", "3D payment failed"},
		{"fail url with a response only", map[string]string{"status": "FAILED", "Response": "Error"}, provider.StatusFailed, "Error", "3D payment failed"},
		{"unknown status", map[string]string{"status": "LATER"}, provider.StatusPending, "", "3D payment pending"},
	} {
		tc.data["paymentId"], tc.data["traceId"] = "O1", "T1"
		res, err := p.Complete3DPayment(context.Background(), state, tc.data)
		if err != nil || res.Status != tc.status || res.ErrorCode != tc.code || res.Message != tc.message || res.Success != (tc.status == provider.StatusSuccessful) {
			t.Errorf("%s: %+v, %v", tc.name, res, err)
			continue
		}
		if res.PaymentID != "O1" || res.TransactionID != "T1" || res.Amount != 10 || res.RedirectURL != state.OriginalCallback {
			t.Errorf("%s: payment fields %+v", tc.name, res)
		}
	}
}

func TestCancelAndRefundTargetTheOriginalOrder(t *testing.T) {
	ctx := context.Background()
	paymentID := providertest.LogRow(t, "ziraat", `{"3DRequestForm":{"orderId":"O-9"}}`)
	p, bank := newBankProvider(t)
	cancel, refund := provider.CancelRequest{PaymentID: paymentID}, provider.RefundRequest{PaymentID: paymentID, RefundAmount: 40.1}

	bank.Answer(`{"respCode":"0000","transactionId":"R1","orderId":"O-0","order":{"orderId":"O-9"}}`)
	if res, err := p.CancelPayment(ctx, cancel); err != nil || !res.Success || res.TransactionID != "R1" || res.OrderID != "O-9" {
		t.Errorf("cancel: %+v, %v", res, err)
	}
	sent := bank.Last(t)
	if body := sent.JSON(t); body["txnCode"] != txnCodeCancel || body["order"].(map[string]any)["orderId"] != "O-9" {
		t.Errorf("cancel sent %v", body)
	}
	if got := sent.Header.Get("auth-hash"); got != p.generateAuthHash(string(sent.Body)) {
		t.Errorf("auth-hash %q does not sign the body sent", got)
	}
	if res, err := p.RefundPayment(ctx, refund); err != nil || !res.Success || res.RefundID != "R1" {
		t.Errorf("refund: %+v, %v", res, err)
	}
	if body := bank.Last(t).JSON(t); body["txnCode"] != txnCodeRefund || body["transaction"].(map[string]any)["amount"] != 4010.0 {
		t.Errorf("refund sent %v", body)
	}

	for answer, message := range map[string]string{`{"respCode":"12","respText":"refused"}`: "refused", `{"respCode":"12"}`: "Payment failed"} {
		bank.Answer(answer)
		if res, err := p.CancelPayment(ctx, cancel); err != nil || res.Success || res.Status != provider.StatusFailed || res.ErrorCode != "12" || res.Message != message {
			t.Errorf("refused cancel %s: %+v, %v", answer, res, err)
		}
		if res, err := p.RefundPayment(ctx, refund); err != nil || res.Success || res.ErrorCode != "12" {
			t.Errorf("refused refund %s: %+v, %v", answer, res, err)
		}
	}

	bank.LostAnswers(t, "cancel", func() error { _, err := p.CancelPayment(ctx, cancel); return err })
	bank.LostAnswers(t, "refund", func() error { _, err := p.RefundPayment(ctx, refund); return err })
	bank.NothingSent(t, "cancel without id", func() error { _, err := p.CancelPayment(ctx, provider.CancelRequest{}); return err })
	bank.NothingSent(t, "refund without id", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{RefundAmount: 1}); return err })
	bank.NothingSent(t, "refund of nothing", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{PaymentID: paymentID}); return err })
	if res, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: paymentID}); err == nil {
		t.Errorf("Ziraat has no status inquiry, yet it answered %+v", res)
	}
}
