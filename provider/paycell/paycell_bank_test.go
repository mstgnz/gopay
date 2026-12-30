package paycell

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

const refusedAnswer = `{"responseHeader":{"transactionId":"T1","responseCode":"4001","responseDescription":"no limit"}}`

func newBankProvider(t *testing.T, logs paymentLogReader) (*PaycellProvider, *providertest.Bank) {
	t.Helper()
	bank := providertest.NewBank(t)
	p := NewProvider().Clone().(*PaycellProvider)
	if err := p.Initialize(map[string]string{
		"username": "user", "password": "pass", "merchantId": "9998", "secureCode": "secure", "eulaId": "17", "environment": "sandbox",
	}); err != nil {
		t.Fatal(err)
	}
	p.logWriter, p.logReader = newLogRecorder().write, logs
	pointProviderAtTestServer(p, bank.URL)
	return p, bank
}

// approved is a Paycell success answer with extra fields.
func approved(t *testing.T, fields map[string]any) string {
	t.Helper()
	answer := map[string]any{"responseHeader": map[string]any{"transactionId": "T1", "responseCode": "0", "responseDescription": "Success"}}
	for k, v := range fields {
		answer[k] = v
	}
	b, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func provisionLogs() *fakeLogReader {
	return &fakeLogReader{
		values: map[string]string{"msisdn": "5551234567"},
		paths:  map[string]string{"providerProvisionRequest.referenceNumber": "REF-9", "providerProvisionRequest.amount": "10050"},
	}
}

func TestCancelAndRefundTargetTheProvision(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t, provisionLogs())
	cancel, refund := provider.CancelRequest{PaymentID: "P1"}, provider.RefundRequest{PaymentID: "P1", RefundAmount: 40.1}

	bank.Answer(approved(t, nil))
	if res, err := p.CancelPayment(ctx, cancel); err != nil || !res.Success || res.Status != provider.StatusCancelled || res.PaymentID != "P1" || res.TransactionID != "T1" {
		t.Errorf("cancel: %+v, %v", res, err)
	}
	if sent := bank.Last(t); sent.Path != endpointReverse || sent.JSON(t)["originalReferenceNumber"] != "REF-9" || sent.JSON(t)["amount"] != "10050" {
		t.Errorf("cancel sent %s %s", sent.Path, sent.Body)
	}
	if res, err := p.RefundPayment(ctx, refund); err != nil || !res.Success || res.RefundID != "T1" || res.RefundAmount != 40.1 {
		t.Errorf("refund: %+v, %v", res, err)
	}
	if sent := bank.Last(t); sent.Path != endpointRefundAll || sent.JSON(t)["originalReferenceNumber"] != "REF-9" || sent.JSON(t)["amount"] != "4010" {
		t.Errorf("refund sent %s %s", sent.Path, sent.Body)
	}

	// 3023 is "still processing": the money may move yet, so it must not read as a definite no.
	bank.Answer(`{"responseHeader":{"responseCode":"3023","responseDescription":"processing"}}`)
	if res, err := p.CancelPayment(ctx, cancel); err != nil || res.Success || res.Declined || res.ErrorCode != "3023" {
		t.Errorf("cancel in process: %+v, %v", res, err)
	}
	if res, err := p.RefundPayment(ctx, refund); err != nil || res.Success || res.Declined || res.ErrorCode != "3023" {
		t.Errorf("refund in process: %+v, %v", res, err)
	}

	bank.LostAnswers(t, "cancel", func() error { _, err := p.CancelPayment(ctx, cancel); return err })
	bank.LostAnswers(t, "refund", func() error { _, err := p.RefundPayment(ctx, refund); return err })
	bank.LostAnswers(t, "ledger", func() error { _, err := p.RefundLedger(ctx, "P1", 0); return err })
	bank.NothingSent(t, "cancel without id", func() error { _, err := p.CancelPayment(ctx, provider.CancelRequest{}); return err })
	bank.NothingSent(t, "refund without id", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{RefundAmount: 1}); return err })
	bank.NothingSent(t, "refund of nothing", func() error { _, err := p.RefundPayment(ctx, provider.RefundRequest{PaymentID: "P1"}); return err })
}

// A guessed reference would move another payment's money.
func TestCancelAndRefundStopWithoutTheProvisionRecord(t *testing.T) {
	ctx := context.Background()
	for _, missing := range []string{"providerProvisionRequest.referenceNumber", "providerProvisionRequest.amount", "msisdn"} {
		logs := provisionLogs()
		delete(logs.paths, missing)
		delete(logs.values, missing)
		p, bank := newBankProvider(t, logs)
		bank.NothingSent(t, "cancel without "+missing, func() error { _, err := p.CancelPayment(ctx, provider.CancelRequest{PaymentID: "P1"}); return err })
		if strings.HasSuffix(missing, "amount") {
			continue // a refund's amount comes from the request
		}
		bank.NothingSent(t, "refund without "+missing, func() error {
			_, err := p.RefundPayment(ctx, provider.RefundRequest{PaymentID: "P1", RefundAmount: 1})
			return err
		})
		if _, err := p.RefundLedger(ctx, "P1", 0); err == nil {
			t.Errorf("ledger read without %s", missing)
		}
	}
}

func Test3DStart(t *testing.T) {
	providertest.RequireDB(t)
	ctx := context.Background()
	p, bank := newBankProvider(t, nil)
	request := providertest.PaymentRequest()
	bank.On(http.MethodPost, endpointGetCardTokenSecure, `{"header":{"responseCode":"0"},"cardToken":"CARD-TOKEN"}`)
	bank.On(http.MethodPost, endpointGetThreeDSession, approved(t, map[string]any{"threeDSessionId": "3D-1"}))
	saved := provider.SavedCardPaymentRequest{TenantID: 1, MSISDN: "+905551234567", ProviderCardID: "CARD-1", Amount: 10.5, Currency: "TRY", CallbackURL: request.CallbackURL}

	for name, tc := range map[string]struct {
		start        func() (*provider.PaymentResponse, error)
		field, value string
	}{
		"card":       {func() (*provider.PaymentResponse, error) { return p.Create3DPayment(ctx, request) }, "cardToken", "CARD-TOKEN"},
		"saved card": {func() (*provider.PaymentResponse, error) { return p.Create3DPaymentWithSavedCard(ctx, saved) }, "cardId", "CARD-1"},
	} {
		res, err := tc.start()
		if err != nil || !res.Success || res.PaymentID != "3D-1" || !strings.Contains(res.HTML, bank.URL+endpointThreeDSecure) || !strings.Contains(res.HTML, `value="3D-1"`) {
			t.Fatalf("%s: %+v, %v", name, res, err)
		}
		if body := bank.Last(t).JSON(t); body[tc.field] != tc.value {
			t.Errorf("%s: session request %v", name, body)
		}
		_, link, _ := strings.Cut(res.HTML, `name="callbackurl" value="`)
		link, _, _ = strings.Cut(link, `"`)
		back, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		if state, err := provider.RetrieveCallbackState(ctx, "paycell", back.Query().Get("state")); err != nil || state.PaymentID != "3D-1" || state.TenantID != 1 {
			t.Errorf("%s: callback state %+v, %v", name, state, err)
		}
	}

	bank.On(http.MethodPost, endpointGetThreeDSession, refusedAnswer)
	if res, err := p.Create3DPayment(ctx, request); err == nil {
		t.Errorf("a refused session started a payment: %+v", res)
	}
	if res, err := p.Create3DPaymentWithSavedCard(ctx, saved); err == nil {
		t.Errorf("a refused session started a saved-card payment: %+v", res)
	}
	saved.CallbackURL = ""
	if _, err := p.Create3DPaymentWithSavedCard(ctx, saved); err == nil {
		t.Error("a saved-card 3D start without a callback URL was accepted")
	}
	if _, err := p.Create3DPaymentWithSavedCard(ctx, provider.SavedCardPaymentRequest{}); err == nil {
		t.Error("a saved-card 3D start without a card was accepted")
	}
	for _, start := range []func(context.Context, provider.PaymentRequest) (*provider.PaymentResponse, error){p.CreatePayment, p.Create3DPayment} {
		if _, err := start(ctx, provider.PaymentRequest{}); err == nil {
			t.Error("an empty payment was accepted")
		}
	}
}

func Test3DStartWithALostAnswerIsAnError(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t, nil)
	start := func() error { _, err := p.Create3DPayment(ctx, providertest.PaymentRequest()); return err }
	bank.LostAnswers(t, "card token", start)
	bank.LostAnswers(t, "saved card session", func() error {
		_, err := p.Create3DPaymentWithSavedCard(ctx, provider.SavedCardPaymentRequest{ProviderCardID: "C", CallbackURL: "https://shop.example"})
		return err
	})
	bank.On(http.MethodPost, endpointGetCardTokenSecure, `{"header":{"responseCode":"0"},"cardToken":"CARD-TOKEN"}`)
	bank.LostAnswers(t, "session", start)
}

func TestComplete3DProvisionsOnceAfterA3DYes(t *testing.T) {
	ctx := context.Background()
	state := &provider.CallbackState{PaymentID: "3D-1", Amount: 100.5, Currency: "TRY", Installment: 3, OriginalCallback: "https://shop.example/return"}
	provisions := func(bank *providertest.Bank) (sent []providertest.Request) {
		for _, r := range bank.Requests() {
			if r.Path == endpointProvisionAll {
				sent = append(sent, r)
			}
		}
		return sent
	}
	yes := approved(t, map[string]any{"threeDOperationResult": map[string]any{"threeDResult": "0"}})

	for field, value := range map[string]string{"cardToken": "CARD-TOKEN", "cardId": "CARD-1"} {
		logs := provisionLogs()
		logs.values[map[string]string{"cardToken": "cardToken", "cardId": "savedCardId"}[field]] = value
		p, bank := newBankProvider(t, logs)
		bank.On(http.MethodPost, endpointGetThreeDSessionResult, yes)
		bank.On(http.MethodPost, endpointProvisionAll, approved(t, nil))
		bank.On(http.MethodPost, endpointInquireAll, approved(t, map[string]any{"provisionList": []any{map[string]any{"responseCode": "0", "amount": "10050"}}}))
		res, err := p.Complete3DPayment(ctx, state, nil)
		if err != nil || !res.Success || res.Status != provider.StatusSuccessful || res.PaymentID != "3D-1" || res.Amount != 100.5 || res.RedirectURL != state.OriginalCallback {
			t.Fatalf("%s: %+v, %v", field, res, err)
		}
		sent := provisions(bank)
		if len(sent) != 1 {
			t.Fatalf("%s: %d provisions", field, len(sent))
		}
		if body := sent[0].JSON(t); body[field] != value || body["amount"] != "10050" || body["threeDSessionId"] != "3D-1" || body["installmentCount"] != 3.0 {
			t.Errorf("%s: provision %v", field, body)
		}

		bank.On(http.MethodPost, endpointInquireAll, "<html>")
		if res, err := p.Complete3DPayment(ctx, state, nil); err == nil {
			t.Errorf("%s: a payment that cannot be read back answered %+v", field, res)
		}
		bank.On(http.MethodPost, endpointProvisionAll, "<html>")
		if res, err := p.Complete3DPayment(ctx, state, nil); err == nil {
			t.Errorf("%s: a lost provision answered %+v", field, res)
		}
	}

	logs := provisionLogs()
	logs.values["cardToken"] = "CARD-TOKEN"
	p, bank := newBankProvider(t, logs)
	bank.Answer(approved(t, map[string]any{"mdErrorMessage": "wrong password", "threeDOperationResult": map[string]any{"threeDResult": "10009"}}))
	if res, err := p.Complete3DPayment(ctx, state, nil); err != nil || res.Success || res.Status != provider.StatusFailed || res.Message != "wrong password" || res.ErrorCode != "10009" {
		t.Errorf("rejected 3D: %+v, %v", res, err)
	}
	bank.LostAnswers(t, "3D result", func() error { _, err := p.Complete3DPayment(ctx, state, nil); return err })
	for _, key := range []string{"cardToken", "msisdn"} {
		logs := provisionLogs()
		logs.values["cardToken"] = "CARD-TOKEN"
		delete(logs.values, key)
		p, bank := newBankProvider(t, logs)
		if _, err := p.Complete3DPayment(ctx, state, nil); err == nil || len(bank.Requests()) != 0 {
			t.Errorf("completed without %s: %v", key, err)
		}
	}
	if n := len(provisions(bank)); n != 0 {
		t.Errorf("%d provisions sent without a 3D yes", n)
	}
}

func TestPayWithSavedCard(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t, nil)
	request := provider.SavedCardPaymentRequest{MSISDN: "+905551234567", ProviderCardID: "CARD-1", Amount: 10.5, Currency: "TRY"}
	bank.Answer(approved(t, nil))
	if res, err := p.PayWithSavedCard(ctx, request); err != nil || !res.Success || res.Status != provider.StatusSuccessful || res.PaymentID != "T1" || res.Amount != 10.5 {
		t.Errorf("payment: %+v, %v", res, err)
	}
	body := bank.Last(t).JSON(t)
	if _, hasToken := body["cardToken"]; hasToken || body["cardId"] != "CARD-1" || body["amount"] != "1050" || body["msisdn"] != "5551234567" || body["installmentCount"] != 1.0 {
		t.Errorf("sent %v", body)
	}
	bank.Answer(refusedAnswer)
	if res, err := p.PayWithSavedCard(ctx, request); err != nil || res.Success || res.Status != provider.StatusFailed || res.ErrorCode != "4001" || res.Message != "no limit" {
		t.Errorf("refused: %+v, %v", res, err)
	}
	bank.LostAnswers(t, "payment", func() error { _, err := p.PayWithSavedCard(ctx, request); return err })

	before := len(bank.Requests())
	for name, spoil := range map[string]func(*provider.SavedCardPaymentRequest){
		"card": func(r *provider.SavedCardPaymentRequest) { r.ProviderCardID = "" }, "amount": func(r *provider.SavedCardPaymentRequest) { r.Amount = 0 },
		"currency": func(r *provider.SavedCardPaymentRequest) { r.Currency = "" },
	} {
		bad := request
		spoil(&bad)
		if _, err := p.PayWithSavedCard(ctx, bad); err == nil {
			t.Errorf("a payment without %s was accepted", name)
		}
	}
	if n := len(bank.Requests()) - before; n != 0 {
		t.Errorf("%d incomplete payments reached Paycell", n)
	}
}

func TestCardWallet(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t, nil)
	const phone = "+905551234567"
	card := providertest.PaymentRequest().CardInfo
	bank.On(http.MethodPost, endpointGetCardTokenSecure, `{"header":{"responseCode":"0"},"cardToken":"CARD-TOKEN"}`)

	for name, tc := range map[string]struct {
		path, answer string
		call         func() (ok bool, code string, err error)
		sent         map[string]string
	}{
		"send code": {endpointSendOTP, approved(t, map[string]any{"token": "OTP-TOKEN"}), func() (bool, string, error) {
			r, err := p.SendCardOTP(ctx, provider.CardOTPSendRequest{MSISDN: phone})
			if err != nil {
				return false, "", err
			}
			return r.Success && r.Token == "OTP-TOKEN" && r.ReferenceNumber == bank.Last(t).JSON(t)["referenceNumber"], r.ErrorCode, nil
		}, map[string]string{"merchantCode": "9998"}},
		"check code": {endpointValidateOTP, approved(t, nil), func() (bool, string, error) {
			r, err := p.ValidateCardOTP(ctx, provider.CardOTPValidateRequest{MSISDN: phone, ReferenceNumber: "REF", OTP: "123456", Token: "OTP-TOKEN"})
			if err != nil {
				return false, "", err
			}
			return r.Success, r.ErrorCode, nil
		}, map[string]string{"otp": "123456", "referenceNumber": "REF", "token": "OTP-TOKEN"}},
		"list": {endpointGetPaymentMethods, approved(t, map[string]any{"cardList": []any{map[string]any{"cardId": "CARD-1", "maskedCardNo": "4111****1111", "alias": "mine"}}}), func() (bool, string, error) {
			r, err := p.ListProviderCards(ctx, provider.ListCardsRequest{MSISDN: phone, ReferenceNumber: "REF"})
			if err != nil {
				return false, "", err
			}
			return r.Success && len(r.Cards) == 1 && r.Cards[0].ProviderCardID == "CARD-1" && r.Cards[0].Alias == "mine", r.ErrorCode, nil
		}, map[string]string{"referenceNumber": "REF"}},
		"delete": {endpointDeleteCard, approved(t, nil), func() (bool, string, error) {
			r, err := p.DeleteProviderCard(ctx, provider.DeleteCardRequest{MSISDN: phone, ProviderCardID: "CARD-1"})
			if err != nil {
				return false, "", err
			}
			return r.Success, r.ErrorCode, nil
		}, map[string]string{"cardId": "CARD-1"}},
		"register": {endpointRegisterCard, approved(t, map[string]any{"cardId": "CARD-1", "maskedCardNo": "4111****1111"}), func() (bool, string, error) {
			r, err := p.RegisterCard(ctx, provider.RegisterCardRequest{MSISDN: phone, Card: card, Alias: "mine"})
			if r == nil {
				return false, "", err
			}
			return r.Success && r.ProviderCardID == "CARD-1" && r.MaskedCardNo == "4111****1111", r.ErrorCode, nil
		}, map[string]string{"cardToken": "CARD-TOKEN", "alias": "mine", "eulaId": "17"}},
	} {
		bank.Answer(tc.answer)
		if ok, _, err := tc.call(); !ok || err != nil {
			t.Errorf("%s: %v, %v", name, ok, err)
		}
		sent := bank.Last(t)
		body := sent.JSON(t)
		if sent.Path != tc.path || body["msisdn"] != "5551234567" {
			t.Errorf("%s sent %s %v", name, sent.Path, body)
		}
		for key, want := range tc.sent {
			if body[key] != want {
				t.Errorf("%s: %s = %v, want %q", name, key, body[key], want)
			}
		}
		if strings.Contains(string(sent.Body), card.CardNumber) {
			t.Errorf("%s: the card number left with a wallet request", name)
		}
		bank.Answer(refusedAnswer)
		if ok, code, _ := tc.call(); ok || code != "4001" {
			t.Errorf("%s refused: %v, code %q", name, ok, code)
		}
		bank.LostAnswers(t, name, func() error { _, _, err := tc.call(); return err })
	}
	bank.On(http.MethodPost, endpointGetCardTokenSecure, `{"header":{"responseCode":"9"}}`)
	if _, err := p.RegisterCard(ctx, provider.RegisterCardRequest{MSISDN: phone, Card: card}); err == nil {
		t.Error("a card Paycell did not tokenize was registered")
	}

	before := len(bank.Requests())
	for name, call := range map[string]func() error{
		"code to a short number": func() error { _, err := p.SendCardOTP(ctx, provider.CardOTPSendRequest{MSISDN: "1"}); return err },
		"check without reference": func() error {
			_, err := p.ValidateCardOTP(ctx, provider.CardOTPValidateRequest{MSISDN: phone, OTP: "1"})
			return err
		},
		"check without code": func() error {
			_, err := p.ValidateCardOTP(ctx, provider.CardOTPValidateRequest{MSISDN: phone, ReferenceNumber: "R"})
			return err
		},
		"list of a short number": func() error { _, err := p.ListProviderCards(ctx, provider.ListCardsRequest{MSISDN: "1"}); return err },
		"delete without card": func() error {
			_, err := p.DeleteProviderCard(ctx, provider.DeleteCardRequest{MSISDN: phone})
			return err
		},
		"register a short number": func() error {
			_, err := p.RegisterCard(ctx, provider.RegisterCardRequest{MSISDN: "1", Card: card})
			return err
		},
		"register without card": func() error { _, err := p.RegisterCard(ctx, provider.RegisterCardRequest{MSISDN: phone}); return err },
	} {
		if err := call(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if n := len(bank.Requests()) - before; n != 0 {
		t.Errorf("%d incomplete wallet requests reached Paycell", n)
	}
}

func TestCommission(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t, nil)
	ask := func() (provider.CommissionResponse, error) {
		return p.GetCommission(ctx, provider.CommissionRequest{BinValue: "411111", InstallmentCount: 3, Amount: 100.5})
	}
	bank.Answer(approved(t, map[string]any{"commissionAmount": "2.5", "commissionRate": "2.49", "grossAmount": "100.5", "netAmount": "98"}))
	res, err := ask()
	if err != nil || !res.Success || res.CommissionAmount != 2.5 || res.CommissionRate != 2.49 || res.GrossAmount != 100.5 || res.NetAmount != 98 {
		t.Errorf("commission %+v, %v", res, err)
	}
	if body := bank.Last(t).JSON(t); body["binValue"] != "411111" || body["installmentCount"] != "3" || body["amount"] != 10050.0 {
		t.Errorf("asked %v", body)
	}
	bank.Answer(refusedAnswer)
	if res, err := ask(); err != nil || res.Success || res.Message != "no limit" {
		t.Errorf("refused: %+v, %v", res, err)
	}
	bank.LostAnswers(t, "commission", func() error { _, err := ask(); return err })
}
