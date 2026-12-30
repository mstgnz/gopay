package payten

import (
	"context"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func newBankProvider(t *testing.T) (*PaytenProvider, *providertest.Bank) {
	t.Helper()
	bank := providertest.NewBank(t)
	p := NewProvider().Clone().(*PaytenProvider)
	if err := p.Initialize(tenantConfig("1")); err != nil {
		t.Fatal(err)
	}
	p.baseURL, p.httpClient = bank.URL, bank.Client()
	return p, bank
}

func TestConfigIsRequired(t *testing.T) {
	p := NewProvider().(*PaytenProvider)
	conf := tenantConfig("1")
	if err := p.ValidateConfig(conf); err != nil {
		t.Errorf("complete config: %v", err)
	}
	conf["environment"] = "production"
	if err := p.Initialize(conf); err != nil || p.baseURL != apiProductionURL {
		t.Errorf("production: url %q, %v", p.baseURL, err)
	}
	for _, key := range []string{"merchant", "merchantUser", "merchantPassword", "secretKey"} {
		conf := tenantConfig("1")
		delete(conf, key)
		if err := p.ValidateConfig(conf); err == nil {
			t.Errorf("config without %s is valid", key)
		}
		if err := p.Initialize(conf); err == nil {
			t.Errorf("initialized without %s", key)
		}
	}
}

func TestIncompletePaymentIsRefusedBeforeTheBank(t *testing.T) {
	p, bank := newBankProvider(t)
	for name, spoil := range map[string]func(*provider.PaymentRequest){
		"tenant":   func(r *provider.PaymentRequest) { r.TenantID = 0 },
		"amount":   func(r *provider.PaymentRequest) { r.Amount = 0 },
		"currency": func(r *provider.PaymentRequest) { r.Currency = "" },
		"email":    func(r *provider.PaymentRequest) { r.Customer.Email = "" },
		"card":     func(r *provider.PaymentRequest) { r.CardInfo.CardNumber = "" },
		"cvv":      func(r *provider.PaymentRequest) { r.CardInfo.CVV = "" },
		"expiry":   func(r *provider.PaymentRequest) { r.CardInfo.ExpireYear = "" },
		"callback": func(r *provider.PaymentRequest) { r.CallbackURL = "" },
	} {
		request := providertest.PaymentRequest()
		spoil(&request)
		if _, err := p.Create3DPayment(context.Background(), request); err == nil {
			t.Errorf("3D start without %s was accepted", name)
		}
		if name == "callback" {
			continue // a payment without 3D needs none
		}
		if _, err := p.CreatePayment(context.Background(), request); err == nil {
			t.Errorf("payment without %s was accepted", name)
		}
	}
	if n := len(bank.Requests()); n != 0 {
		t.Errorf("%d incomplete payments reached the bank", n)
	}
}

func TestDirectPayment(t *testing.T) {
	providertest.RequireDB(t)
	ctx := context.Background()
	p, bank := newBankProvider(t)
	request := providertest.PaymentRequest()
	bank.Answer(`{"responseCode":"00","responseMsg":"Approved","transactionId":"T1"}`)
	res, err := p.CreatePayment(ctx, request)
	if err != nil || !res.Success || res.Status != provider.StatusSuccessful || res.PaymentID != "order-1" || res.TransactionID != "T1" || res.Message != "Approved" {
		t.Fatalf("payment: %+v, %v", res, err)
	}
	form := bank.Last(t).Form(t)
	hash, err := p.calculateHash(form)
	if err != nil || form["HASH"] != hash {
		t.Errorf("HASH %q does not sign the form sent (%v)", form["HASH"], err)
	}
	for key, want := range map[string]string{
		"ACTION": actionSale, "MERCHANTPAYMENTID": "order-1", "AMOUNT": "123.45", "SETINSTALLMENT": "3", "CUSTOMERIPADDRESS": "203.0.113.7",
		"ECOM_PAYMENT_CARD_EXPDATE_YEAR": "30", "CUSTOMERNAME": "Ada Yilmaz",
	} {
		if form[key] != want {
			t.Errorf("%s = %q, want %q", key, form[key], want)
		}
	}

	request.ID, request.CardInfo.CardHolderName = "", ""
	for answer, message := range map[string]string{`{"responseCode":"51","responseMsg":"no limit"}`: "no limit", `{"responseCode":"51"}`: "Payment failed"} {
		bank.Answer(answer)
		res, err := p.CreatePayment(ctx, request)
		if err != nil || res.Success || res.Status != provider.StatusFailed || res.ErrorCode != "51" || res.Message != message {
			t.Errorf("%s: %+v, %v", answer, res, err)
		}
		if res != nil && !strings.HasPrefix(res.PaymentID, "PAYTEN-") {
			t.Errorf("a payment without an id got %q", res.PaymentID)
		}
	}
	bank.LostAnswers(t, "payment", func() error { _, err := p.CreatePayment(ctx, request); return err })
}

func Test3DStartTakesASessionThenPostsTheCardThere(t *testing.T) {
	providertest.RequireDB(t)
	ctx := context.Background()
	p, bank := newBankProvider(t)
	request := providertest.PaymentRequest()
	bank.Answer(`{"responseCode":"00","sessionToken":"TOKEN"}`)
	res, err := p.Create3DPayment(ctx, request)
	if err != nil || res.Status != provider.StatusPending || res.PaymentID != "order-1" || !strings.Contains(res.HTML, bank.URL+"/post/sale3d/TOKEN") {
		t.Fatalf("start: %+v, %v", res, err)
	}
	form := bank.Last(t).Form(t)
	if form["ACTION"] != actionSession || form["AMOUNT"] != "123.45" || form["CUSTOMER"] != "customer-1" || !strings.Contains(form["RETURNURL"], "/v1/callback/payten?state=") {
		t.Errorf("session request %v", form)
	}
	if form["PAN"] != "" {
		t.Error("the session request carries the card; only the payer's form may")
	}

	request.ID, request.Customer.ID, request.CardInfo.CardHolderName, request.InstallmentCount = "", "", "", 1
	if res, err := p.Create3DPayment(ctx, request); err != nil || !strings.Contains(res.HTML, `value="Ada Yilmaz"`) || strings.Contains(res.HTML, "installmentCount") {
		t.Errorf("start without optional fields: %+v, %v", res, err)
	}
	for _, answer := range []string{`{"responseCode":"99","errorMsg":"closed"}`, `{"responseCode":"00"}`} {
		bank.Answer(answer)
		if res, err := p.Create3DPayment(ctx, request); err == nil {
			t.Errorf("%s started a payment: %+v", answer, res)
		}
	}
	bank.LostAnswers(t, "session", func() error { _, err := p.Create3DPayment(ctx, request); return err })
}

func TestCallbackCountsOnlyWhenSigned(t *testing.T) {
	p, _ := newBankProvider(t)
	state := &provider.CallbackState{Amount: 10, Currency: "TRY", OriginalCallback: "https://shop.example/return"}
	complete := func(data map[string]string, sign bool) (*provider.PaymentResponse, error) {
		if sign {
			hash, err := p.calculateHash(data)
			if err != nil {
				t.Fatal(err)
			}
			data["HASH"] = hash
		}
		return p.Complete3DPayment(context.Background(), state, data)
	}
	for _, tc := range []struct {
		name, md, response, message string
		success                     bool
		want                        string
	}{
		{"approved", "1", "Approved", "", true, "3D payment completed successfully"},
		{"3D failed", "0", "Approved", "", false, "3D payment failed"},
		{"declined", "1", "Declined", "no limit", false, "no limit"},
	} {
		data := map[string]string{"mdStatus": tc.md, "Response": tc.response, "ErrMsg": tc.message, "oid": "order|1", "TransId": "T1"}
		res, err := complete(data, true)
		if err != nil || res.Success != tc.success || res.Message != tc.want || res.PaymentID != "order|1" || res.TransactionID != "T1" || res.Amount != 10 {
			t.Errorf("%s: %+v, %v", tc.name, res, err)
		}
		// Whoever holds the callback URL can post to it; a changed field must not pass.
		data["Response"], data["mdStatus"] = "Approved", "2"
		if res, err := complete(data, false); err == nil {
			t.Errorf("%s: a changed callback answered %+v", tc.name, res)
		}
	}
	if res, err := complete(map[string]string{"mdStatus": "1", "Response": "Approved"}, false); err == nil {
		t.Errorf("an unsigned callback answered %+v", res)
	}
}

func TestCancelAndRefundTargetTheOriginalOrder(t *testing.T) {
	ctx := context.Background()
	paymentID := providertest.LogRow(t, "payten", `{"providerRequest":{"MERCHANTPAYMENTID":"O-9"}}`)
	p, bank := newBankProvider(t)
	cancel, refund := provider.CancelRequest{PaymentID: paymentID}, provider.RefundRequest{PaymentID: paymentID, RefundAmount: 40.1}

	bank.Answer(`{"responseCode":"00","responseMsg":"Approved","transactionId":"R1"}`)
	if res, err := p.CancelPayment(ctx, cancel); err != nil || !res.Success || res.PaymentID != paymentID || res.TransactionID != "R1" {
		t.Errorf("cancel: %+v, %v", res, err)
	}
	if form := bank.Last(t).Form(t); form["ACTION"] != actionVoid || form["MERCHANTPAYMENTID"] != "O-9" {
		t.Errorf("cancel sent %v", form)
	}
	if res, err := p.RefundPayment(ctx, refund); err != nil || !res.Success || res.RefundID != "R1" || res.RefundAmount != 40.1 || res.Message != "Approved" {
		t.Errorf("refund: %+v, %v", res, err)
	}
	if form := bank.Last(t).Form(t); form["ACTION"] != actionRefund || form["MERCHANTPAYMENTID"] != "O-9" || form["AMOUNT"] != "40.10" {
		t.Errorf("refund sent %v", form)
	}
	bank.Answer(`{"responseCode":"12","responseMsg":"refused"}`)
	if res, err := p.RefundPayment(ctx, refund); err != nil || res.Success || res.ErrorCode != "12" || res.Message != "refused" {
		t.Errorf("refused refund: %+v, %v", res, err)
	}

	bank.LostAnswers(t, "cancel", func() error { _, err := p.CancelPayment(ctx, cancel); return err })
	bank.LostAnswers(t, "refund", func() error { _, err := p.RefundPayment(ctx, refund); return err })
	bank.NothingSent(t, "cancel without id", func() error { _, err := p.CancelPayment(ctx, provider.CancelRequest{}); return err })
	bank.NothingSent(t, "refund without id", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{RefundAmount: 1}); return err })
	bank.NothingSent(t, "refund of nothing", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{PaymentID: paymentID}); return err })
	if res, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: paymentID}); err == nil {
		t.Errorf("Payten has no status inquiry, yet it answered %+v", res)
	}
}
