package v1

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/provider"
)

func TestPaymentFlowChargesRecordsAndRefunds(t *testing.T) {
	shop := newFlow(t).newTenant()
	bank := shop.useFakeBank()

	reference := unique("order")
	var paid provider.PaymentResponse
	shop.pay(http.MethodPost, "", startBody(reference, 100, false)).want(t, http.StatusOK).into(t, &paid)
	if paid.Status != provider.StatusSuccessful || paid.Amount != 100 || paid.SessionID != "session-"+reference {
		t.Fatalf("answer %+v", paid)
	}
	if n := count(t, `SELECT count(*) FROM payments WHERE tenant_id = $1 AND consumer_reference = $2 AND provider_payment_id = $3 AND status = 'successful'`,
		shop.id, reference, paid.PaymentID); n != 1 {
		t.Errorf("%d payments rows, want 1", n)
	}

	var status provider.PaymentResponse
	shop.pay(http.MethodGet, "/"+paid.PaymentID, nil).want(t, http.StatusOK).into(t, &status)
	if status.Status != provider.StatusSuccessful {
		t.Errorf("status %s", status.Status)
	}

	// Refunds in turn are not duplicates. The payment stays paid until all of it went back.
	for _, step := range []struct {
		amount, total float64
		status        provider.PaymentStatus
	}{{30, 30, provider.StatusSuccessful}, {20, 50, provider.StatusSuccessful}, {50, 100, provider.StatusRefunded}} {
		var refund provider.RefundResponse
		shop.pay(http.MethodPost, "/refund", map[string]any{"paymentId": paid.PaymentID, "refundAmount": step.amount}).want(t, http.StatusOK).into(t, &refund)
		if !refund.Success || refund.Status != "refunded" || refund.RefundAmount != step.amount || refund.ResultCode != "" {
			t.Errorf("refund of %v answered %+v", step.amount, refund)
		}
		if n := count(t, `SELECT count(*) FROM payments WHERE tenant_id = $1 AND provider_payment_id = $2 AND status = $3`, shop.id, paid.PaymentID, string(step.status)); n != 1 {
			t.Errorf("after %v returned the payment is not stored as %s", step.total, step.status)
		}
		var now provider.PaymentResponse
		shop.pay(http.MethodGet, "/"+paid.PaymentID, nil).want(t, http.StatusOK).into(t, &now)
		if now.Status != step.status || now.Amount != 100 || now.RefundedAmount != step.total || now.Currency != "TRY" {
			t.Errorf("after %v returned the status answers %+v, want %s", step.total, now, step.status)
		}
	}
	if p := bank.payment(paid.PaymentID); p.refunded != 100 || p.refunds != 3 {
		t.Errorf("the bank returned %v in %d refunds, want 100 in 3", p.refunded, p.refunds)
	}
	if n := count(t, `SELECT count(*) FROM payment_operations WHERE tenant_id = $1 AND outcome = 'succeeded'`, shop.id); n != 3 {
		t.Errorf("%d succeeded operations, want 3", n)
	}

	var leaked int
	if err := config.App().DB.QueryRow(`SELECT count(*) FROM paycell WHERE tenant_id = $1 AND (request::text LIKE '%4111111111111111%' OR request->'cardInfo'->>'cvv' = '123')`, shop.id).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("%d log rows hold the card in clear (%v)", leaked, err)
	}
}

func TestPaymentFlowCancels(t *testing.T) {
	shop := newFlow(t).newTenant()
	bank := shop.useFakeBank()
	id := shop.start(40)

	var cancelled provider.PaymentResponse
	shop.pay(http.MethodDelete, "/"+id, map[string]any{"reason": "customer"}).want(t, http.StatusOK).into(t, &cancelled)
	if !bank.payment(id).cancelled {
		t.Error("the bank did not cancel")
	}
	// The bank sends no amount or currency with a cancel; the payment's own are answered.
	if !cancelled.Success || cancelled.Status != provider.StatusCancelled || cancelled.Amount != 40 || cancelled.Currency != "TRY" || cancelled.ResultCode != "" {
		t.Errorf("cancel answered %+v", cancelled)
	}
	if n := count(t, `SELECT count(*) FROM payments WHERE tenant_id = $1 AND provider_payment_id = $2 AND status = 'cancelled'`, shop.id, id); n != 1 {
		t.Errorf("%d cancelled payments, want 1", n)
	}
}

// A lost answer may have moved the money, so the next refund is refused instead of sent again. This is
// the rule every provider without a readable ledger follows.
func TestRefundAfterALostAnswerIsNotSentAgain(t *testing.T) {
	shop := newFlow(t).newTenant()
	bank := shop.useFakeBank()
	id := shop.start(100)
	refund := map[string]any{"paymentId": id, "refundAmount": 25}

	bank.set(func(b *bankLedger) { b.lostAnswer = errors.New("read timeout") })
	if a := shop.pay(http.MethodPost, "/refund", refund); a.Status < 500 {
		t.Fatalf("lost answer: status %d", a.Status)
	}
	bank.set(func(b *bankLedger) { b.lostAnswer = nil })

	shop.pay(http.MethodPost, "/refund", refund).want(t, http.StatusConflict)
	shop.pay(http.MethodDelete, "/"+id, nil).want(t, http.StatusConflict)
	if p := bank.payment(id); p.refunds != 1 || p.cancelled {
		t.Errorf("the bank saw %d refunds, cancelled %v; want 1 and no cancel", p.refunds, p.cancelled)
	}
}

func TestARefusedRefundLeavesThePaymentOpen(t *testing.T) {
	shop := newFlow(t).newTenant()
	bank := shop.useFakeBank()
	id := shop.start(100)
	refund := map[string]any{"paymentId": id, "refundAmount": 10}

	bank.set(func(b *bankLedger) { b.declined = true })
	for name, a := range map[string]answer{"refund": shop.pay(http.MethodPost, "/refund", refund), "cancel": shop.pay(http.MethodDelete, "/"+id, nil)} {
		if data := a.want(t, http.StatusOK).data(t); a.Success || data["status"] != "failed" || data["resultCode"] != "DECLINED" {
			t.Errorf("a refused %s answered %s", name, a.Body)
		}
	}
	bank.set(func(b *bankLedger) { b.declined = false })
	shop.pay(http.MethodPost, "/refund", refund).want(t, http.StatusOK)
	if p := bank.payment(id); p.refunds != 1 {
		t.Errorf("%d refunds, want 1", p.refunds)
	}
}

func TestPaymentStartRefusals(t *testing.T) {
	shop := newFlow(t).newTenant()
	bank := shop.useFakeBank()

	installments := startBody(unique("order"), 100, false)
	installments["installmentCount"] = 3
	for name, tc := range map[string]struct {
		path   string
		body   any
		status int
	}{
		"broken json":            {"/v1/payments/paycell?environment=sandbox", "{", http.StatusBadRequest},
		"no environment":         {"/v1/payments/paycell", startBody(unique("order"), 1, false), http.StatusBadRequest},
		"unknown environment":    {"/v1/payments/paycell?environment=test", startBody(unique("order"), 1, false), http.StatusBadRequest},
		"small installment sale": {"/v1/payments/paycell?environment=sandbox", installments, http.StatusInternalServerError},
		"provider not set up":    {"/v1/payments/stripe?environment=sandbox", startBody(unique("order"), 1, false), http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			if a := shop.do(http.MethodPost, tc.path, tc.body); a.Status != tc.status || a.Success {
				t.Errorf("status %d success %v, want %d: %s", a.Status, a.Success, tc.status, a.Body)
			}
		})
	}
	if n := bank.called("payment"); n != 0 {
		t.Errorf("a refused start reached the bank %d times", n)
	}

	shop.send("", http.MethodPost, "/v1/payments/paycell?environment=sandbox", startBody(unique("order"), 1, false)).want(t, http.StatusUnauthorized)

	for name, tc := range map[string]struct {
		err          error
		code, result string
	}{
		"unreachable": {fmt.Errorf("dial: %w", provider.ErrProviderUnreachable), "PROVIDER_UNREACHABLE", "PROVIDER_UNREACHABLE"},
		"other":       {errors.New("bank said no"), "PAYMENT_ERROR", ""},
	} {
		t.Run(name, func(t *testing.T) {
			bank.set(func(b *bankLedger) { b.startErr = tc.err })
			reference := unique("order")
			if a := shop.pay(http.MethodPost, "", startBody(reference, 5, false)).want(t, http.StatusInternalServerError); a.ErrorCode != tc.code || a.ResultCode != tc.result {
				t.Errorf("errorCode %q resultCode %q, want %q %q", a.ErrorCode, a.ResultCode, tc.code, tc.result)
			}
			// A failed start closes its row, so the consumer can try the same order again.
			bank.set(func(b *bankLedger) { b.startErr = nil })
			shop.pay(http.MethodPost, "", startBody(reference, 5, false)).want(t, http.StatusOK)
		})
	}
}

// start3D starts a 3D payment and returns its id and the callback URL the bank holds.
func (c *tenant) start3D(bank *bankLedger) (string, string) {
	c.t.Helper()
	var started provider.PaymentResponse
	c.pay(http.MethodPost, "", startBody(unique("order"), 75, true)).want(c.t, http.StatusOK).into(c.t, &started)
	if started.Status != provider.StatusPending || started.HTML == "" {
		c.t.Fatalf("3D start answered %+v", started)
	}
	return started.PaymentID, bank.payment(started.PaymentID).callback
}

func TestThreeDFlow(t *testing.T) {
	shop := newFlow(t).newTenant()
	bank := shop.useFakeBank()

	for name, tc := range map[string]struct {
		result, stored string
		page           []string
	}{
		"approved": {"ok", "successful", []string{`name="success" value="true"`, `name="status" value="successful"`, `name="amount" value="75.00"`}},
		"rejected": {"no", "failed", []string{`name="success" value="false"`, `name="errorCode" value="3D_REJECTED"`, `name="resultCode" value="DECLINED"`}},
		"broken":   {"broken", "", []string{`name="success" value="false"`, `name="errorCode" value="500"`, `name="resultCode" value="UNKNOWN"`}},
	} {
		t.Run(name, func(t *testing.T) {
			id, callback := shop.start3D(bank)
			page := shop.payerReturns(callback, url.Values{"bankResult": {tc.result}, "paymentId": {"forged"}}).want(t, http.StatusOK)
			if name == "approved" && strings.Contains(page.Body, "resultCode") {
				t.Error("an approved return carries a resultCode")
			}
			for _, want := range append(tc.page, `action="https://shop.example/return"`, `name="sessionId" value="session-`) {
				if !strings.Contains(page.Body, want) {
					t.Errorf("redirect page lacks %s", want)
				}
			}
			if strings.Contains(page.Body, "not readable") {
				t.Error("the payer's page shows the internal error")
			}
			if tc.stored != "" {
				if n := count(t, `SELECT count(*) FROM payments WHERE tenant_id = $1 AND provider_payment_id = $2 AND status = $3`, shop.id, id, tc.stored); n != 1 {
					t.Errorf("payment not stored as %s", tc.stored)
				}
			}

			// The state is single use: a second post must not complete the payment again.
			before := bank.called("complete3d")
			shop.payerReturns(callback, url.Values{"bankResult": {"ok"}}).want(t, http.StatusInternalServerError)
			if bank.called("complete3d") != before {
				t.Error("a replayed callback reached the bank")
			}
		})
	}

	shop.payerReturns("/v1/callback/paycell", nil).want(t, http.StatusBadRequest)
	shop.payerReturns("/v1/callback/paycell?state=123", nil).want(t, http.StatusInternalServerError)

	_, callback := shop.start3D(bank)
	req := httptest.NewRequest(http.MethodPost, callback, strings.NewReader(`{"bankResult":"ok","attempt":1}`))
	req.Header.Set("Content-Type", "application/json")
	if a := shop.serve(req).want(t, http.StatusOK); !strings.Contains(a.Body, `name="success" value="true"`) {
		t.Error("a JSON callback was not read")
	}
}

func TestInquiryRoutes(t *testing.T) {
	shop := newFlow(t).newTenant()
	bank := shop.useFakeBank()

	if a := shop.pay(http.MethodPost, "/installments", map[string]any{"amount": 1500}).want(t, http.StatusOK); !strings.Contains(a.Body, `"installment":3`) {
		t.Errorf("installments: %s", a.Body)
	}
	commission := map[string]any{"binValue": "411111", "installmentCount": 3, "amount": 1500}
	shop.pay(http.MethodPost, "/commission", commission).want(t, http.StatusOK)
	for _, missing := range []string{"binValue", "installmentCount", "amount"} {
		body := map[string]any{}
		for k, v := range commission {
			if k != missing {
				body[k] = v
			}
		}
		if a := shop.pay(http.MethodPost, "/commission", body).want(t, http.StatusInternalServerError); !strings.Contains(a.Error, "required") {
			t.Errorf("without %s: %q", missing, a.Error)
		}
	}

	bank.set(func(b *bankLedger) { b.startErr = errors.New("bank down") })
	for _, path := range []string{"/installments", "/commission"} {
		shop.pay(http.MethodPost, path, commission).want(t, http.StatusInternalServerError)
		shop.pay(http.MethodPost, path, "{").want(t, http.StatusBadRequest)
		shop.do(http.MethodPost, "/v1/payments/paycell"+path, commission).want(t, http.StatusBadRequest)
		shop.do(http.MethodPost, "/v1/payments/stripe"+path+"?environment=sandbox", commission).want(t, http.StatusInternalServerError)
	}
	shop.pay(http.MethodPost, "/installments", map[string]any{"amount": 0}).want(t, http.StatusBadRequest)
	if n := count(t, `SELECT count(*) FROM paycell WHERE tenant_id = $1 AND error_code IN ('INSTALLMENT_COUNT_ERROR', 'COMMISSION_ERROR')`, shop.id); n != 2 {
		t.Errorf("%d failed inquiries logged, want 2", n)
	}
	shop.pay(http.MethodGet, "/"+unique("none"), nil).want(t, http.StatusInternalServerError)
}

func TestSavedCardFlow(t *testing.T) {
	api := newFlow(t)
	shop, other := api.newTenant(), api.newTenant()
	bank := shop.useFakeBank()
	other.useFakeBank()

	otp := map[string]any{"msisdn": "905001112233"}
	shop.pay(http.MethodPost, "/cards/otp/send", otp).want(t, http.StatusOK)
	check := map[string]any{"msisdn": "905001112233", "referenceNumber": "otp-1", "otp": "1234"}
	if a := shop.pay(http.MethodPost, "/cards/otp/validate", check).want(t, http.StatusOK); !a.Success {
		t.Error("the right OTP was refused")
	}

	card := map[string]any{"msisdn": "905001112233", "alias": "my card", "card": startBody("x", 1, false)["cardInfo"]}
	registered := shop.pay(http.MethodPost, "/cards/register", card).want(t, http.StatusOK)
	if strings.Contains(registered.Body, "4111111111111111") {
		t.Error("the answer carries the card number")
	}
	var list []provider.SavedCard
	shop.pay(http.MethodGet, "/cards?msisdn=5001112233", nil).want(t, http.StatusOK).into(t, &list)
	if len(list) != 1 || list[0].Alias != "my card" || list[0].MaskedCardNo != "411111******1111" {
		t.Fatalf("saved cards %+v", list)
	}
	own := fmt.Sprintf("/cards/%d", list[0].ID)

	sale := func(use3D bool) map[string]any {
		return map[string]any{"amount": 12.5, "currency": "TRY", "conversationId": unique("order"), "use3D": use3D, "callbackUrl": "https://shop.example/return"}
	}
	shop.pay(http.MethodPost, own+"/pay", sale(false)).want(t, http.StatusOK)
	var started provider.PaymentResponse
	shop.pay(http.MethodPost, own+"/pay", sale(true)).want(t, http.StatusOK).into(t, &started)
	if started.Status != provider.StatusPending || started.Amount != 12.5 || started.Currency != "TRY" || started.ResultCode != "" {
		t.Errorf("saved-card 3D start answered %+v", started)
	}
	shop.payerReturns(bank.payment(started.PaymentID).callback, url.Values{"bankResult": {"ok"}}).want(t, http.StatusOK)
	if n := count(t, `SELECT count(*) FROM payments WHERE tenant_id = $1 AND status = 'successful' AND channel IN ('saved_card', 'saved_card_3d')`, shop.id); n != 2 {
		t.Errorf("%d successful saved-card payments, want 2", n)
	}

	// Another tenant can neither charge nor delete the card.
	other.pay(http.MethodPost, own+"/pay", sale(false)).want(t, http.StatusNotFound)
	other.pay(http.MethodDelete, own, nil).want(t, http.StatusNotFound)
	stranger := sale(false)
	stranger["msisdn"] = "5009998877"
	shop.pay(http.MethodPost, own+"/pay", stranger).want(t, http.StatusInternalServerError)

	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/cards/otp/send", "{"},
		{http.MethodPost, "/cards/otp/send", map[string]any{}},
		{http.MethodPost, "/cards/otp/validate", "{"},
		{http.MethodPost, "/cards/otp/validate", map[string]any{"otp": "1"}},
		{http.MethodPost, "/cards/register", "{"},
		{http.MethodPost, "/cards/register", map[string]any{}},
		{http.MethodGet, "/cards", nil},
		{http.MethodDelete, "/cards/abc", nil},
		{http.MethodPost, "/cards/abc/pay", nil},
		{http.MethodPost, own + "/pay", "{"},
		{http.MethodPost, own + "/pay", map[string]any{"amount": -1, "currency": "TRY"}},
	} {
		if a := shop.pay(tc.method, tc.path, tc.body); a.Status != http.StatusBadRequest {
			t.Errorf("%s %s %v: status %d, want 400", tc.method, tc.path, tc.body, a.Status)
		}
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/cards/otp/send", otp}, {http.MethodPost, "/cards/otp/validate", check}, {http.MethodPost, "/cards/register", card},
		{http.MethodGet, "/cards?msisdn=5", nil}, {http.MethodDelete, own, nil}, {http.MethodPost, own + "/pay", sale(false)},
	} {
		if a := shop.do(tc.method, "/v1/payments/paycell"+tc.path, tc.body); a.Status != http.StatusBadRequest {
			t.Errorf("%s %s without an environment: status %d, want 400", tc.method, tc.path, a.Status)
		}
	}

	bank.set(func(b *bankLedger) { b.declined = true })
	shop.pay(http.MethodPost, "/cards/register", card).want(t, http.StatusInternalServerError)
	bank.set(func(b *bankLedger) { b.startErr = errors.New("wallet down") })
	shop.pay(http.MethodPost, "/cards/otp/send", otp).want(t, http.StatusInternalServerError)
	shop.pay(http.MethodPost, "/cards/otp/validate", check).want(t, http.StatusInternalServerError)
	shop.pay(http.MethodDelete, own, nil).want(t, http.StatusInternalServerError)
	bank.set(func(b *bankLedger) { b.startErr = fmt.Errorf("dial: %w", provider.ErrProviderUnreachable) })
	if a := shop.pay(http.MethodPost, own+"/pay", sale(false)).want(t, http.StatusInternalServerError); a.ErrorCode != "PROVIDER_UNREACHABLE" || a.ResultCode != "PROVIDER_UNREACHABLE" {
		t.Errorf("an unreachable saved-card start answered %s", a.Body)
	}
	bank.set(func(b *bankLedger) { b.startErr = nil })
	shop.pay(http.MethodDelete, own, nil).want(t, http.StatusOK)
	shop.pay(http.MethodPost, own+"/pay", sale(false)).want(t, http.StatusNotFound)
}
