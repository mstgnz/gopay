package nkolay

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

const commissionTable = `{"COMMISSION_LIST":["odd",{"CODE":1},{"CODE":"NODATA"},` +
	`{"CODE":"OTHERS","DATA":["odd",{"INSTALLMENT":"3"},{"INSTALLMENT":2},{"INSTALLMENT":3,"MERCHANT_COMMISSION_RATE":10},{"INSTALLMENT":6,"MERCHANT_COMMISSION":20}]},` +
	`{"CODE":"EMPTY","DATA":[]}]}`

func newBankProvider(t *testing.T) (*NkolayProvider, *providertest.Bank) {
	t.Helper()
	bank := providertest.NewBank(t)
	p := NewProvider().Clone().(*NkolayProvider)
	if err := p.Initialize(map[string]string{"environment": "sandbox", "tenantId": "1"}); err != nil {
		t.Fatal(err)
	}
	p.baseURL, p.httpClient = bank.URL, bank.Client()
	return p, bank
}

func TestInstallmentOptions(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t)
	ask := func() (provider.InstallmentInquireResponse, error) {
		return p.GetInstallmentCount(ctx, provider.InstallmentInquireRequest{Amount: 100})
	}
	bank.Answer(commissionTable)
	res, err := ask()
	want := []provider.InstallmentInfo{{Installment: 3, Commission: 10}, {Installment: 6, Commission: 20}}
	if got := res.Installments["OTHERS"]; err != nil || len(res.Installments) != 1 || len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("options %+v, %v", res, err)
	}
	if form := bank.Last(t).Form(t); form["amount"] != "100.00" || form["hashDatav2"] == "" {
		t.Errorf("asked %v", form)
	}
	bank.Answer(`{"COMMISSION_LIST":[]}`)
	if res, err := ask(); err == nil {
		t.Errorf("an empty table answered %+v", res)
	}
	bank.LostAnswers(t, "options", func() error { _, err := ask(); return err })
}

// Nkolay adds the instalment commission itself, so the amount sent is the plain one.
func TestStartSendsThePlainAmountSigned(t *testing.T) {
	providertest.RequireDB(t)
	ctx := context.Background()
	p, bank := newBankProvider(t)
	bank.On(http.MethodPost, endpointPaymentInstallments, commissionTable)
	bank.On(http.MethodPost, endpointPayment, `{"RESPONSE_CODE":2,"REFERENCE_CODE":"IKSIRPF1","BANK_REQUEST_MESSAGE":"<form>\r\n  <input></form>"}`)
	res, err := p.Create3DPayment(ctx, providertest.PaymentRequest())
	if err != nil || res.Status != provider.StatusPending || res.PaymentID != "IKSIRPF1" || res.HTML != "<form><input></form>" {
		t.Fatalf("start: %+v, %v", res, err)
	}
	form := bank.Last(t).Form(t)
	if form["amount"] != "123.45" || form["installmentNo"] != "3" || form["use3D"] != "true" || form["cardNumber"] != "4111111111111111" {
		t.Errorf("sent %v", form)
	}
	if want := p.generateSHA1Hash(form["sx"] + form["clientRefCode"] + form["amount"] + form["successUrl"] + form["failUrl"] + form["rnd"] + p.secretKey); form["hashData"] != want {
		t.Error("hashData does not sign the form sent")
	}

	// The reference code comes only with the answer; without it in the state no callback matches the payment.
	back, err := url.Parse(form["successUrl"])
	if err != nil {
		t.Fatal(err)
	}
	state, err := provider.RetrieveCallbackState(ctx, "nkolay", back.Query().Get("state"))
	if err != nil || state.PaymentID != "IKSIRPF1" || state.TenantID != 1 || state.OriginalCallback != "https://shop.example/return" {
		t.Errorf("callback state %+v, %v", state, err)
	}

	bank.On(http.MethodPost, endpointPaymentInstallments, `{}`)
	before := len(bank.Requests())
	if res, err := p.CreatePayment(ctx, providertest.PaymentRequest()); err == nil || len(bank.Requests())-before != 1 {
		t.Errorf("a payment went on without the instalment table: %+v, %v", res, err)
	}
	for _, start := range []func(context.Context, provider.PaymentRequest) (*provider.PaymentResponse, error){p.CreatePayment, p.Create3DPayment} {
		if _, err := start(ctx, provider.PaymentRequest{}); err == nil {
			t.Error("an empty payment was accepted")
		}
	}
}

func TestPaymentAnswers(t *testing.T) {
	providertest.RequireDB(t)
	p, bank := newBankProvider(t)
	request := providertest.PaymentRequest()
	request.InstallmentCount = 0
	for _, tc := range []struct {
		answer        string
		status        provider.PaymentStatus
		code, message string
	}{
		{`{"RESPONSE_CODE":2,"RESPONSE_DATA":"OK","AUTH_CODE":"A1","REFERENCE_CODE":"R1"}`, provider.StatusSuccessful, "", "OK"},
		{`{"RESPONSE_CODE":2}`, provider.StatusSuccessful, "", "Payment successful"},
		{`{"RESPONSE_CODE":0,"ERROR_MESSAGE":"closed"}`, provider.StatusFailed, "GENERAL_ERROR", "closed"},
		{`{"RESPONSE_CODE":1,"RESPONSE_DATA":"bad field"}`, provider.StatusFailed, "INVALID_REQUEST", "bad field"},
		{`{"RESPONSE_CODE":3}`, provider.StatusFailed, "INSUFFICIENT_FUNDS", "Payment failed"},
		{`{"RESPONSE_CODE":4}`, provider.StatusFailed, "INVALID_CARD", "Payment failed"},
		{`{"RESPONSE_CODE":5}`, provider.StatusFailed, "DECLINED", "Payment failed"},
		{`{"RESPONSE_CODE":9}`, provider.StatusFailed, "UNKNOWN_RESPONSE", "Unknown response code"},
		{`{"RESPONSE_DATA":"İşlem BAŞARILI"}`, provider.StatusSuccessful, "", "İşlem BAŞARILI"},
		{`{}`, provider.StatusFailed, "INVALID_RESPONSE", "Invalid response format"},
		{`{"HTML_STRING":"<form></form>"}`, provider.StatusPending, "", ""},
		{`<form action="x"></form>`, provider.StatusPending, "", ""},
		{`FAILED INSUFFICIENT`, provider.StatusFailed, "INSUFFICIENT_FUNDS", "Payment failed"},
		{`FAILED INVALID`, provider.StatusFailed, "INVALID_CARD", "Payment failed"},
		{`ERROR`, provider.StatusFailed, "PAYMENT_FAILED", "Payment failed"},
	} {
		bank.Answer(tc.answer)
		res, err := p.CreatePayment(context.Background(), request)
		if err != nil || res.Status != tc.status || res.ErrorCode != tc.code || res.Message != tc.message || res.Success != (tc.status != provider.StatusFailed) {
			t.Errorf("%s: %+v, %v", tc.answer, res, err)
			continue
		}
		if tc.status == provider.StatusPending && !strings.Contains(res.HTML, "<form") {
			t.Errorf("%s: no form for the payer", tc.answer)
		}
	}
}
