package nkolay

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func TestStatusCarriesCurrencyAndResultCode(t *testing.T) {
	open := fmt.Sprintf("gopay_%d", time.Now().Add(-5*time.Minute).UnixNano())
	old := fmt.Sprintf("gopay_%d", time.Now().Add(-provider.CallbackStateTTL-time.Minute).UnixNano())
	for name, tc := range map[string]struct {
		clientRef string
		rows      []string
		result    provider.ResultCode
	}{
		"paid":                      {open, []string{listRow("IKSIRPF1", open, "SALES", "SUCCESS")}, ""},
		"3D page still open":        {open, []string{listRow("IKSIRPF1", open, "SALES", "NEW")}, ""},
		"never finished":            {old, []string{listRow("IKSIRPF1", old, "SALES", "NEW")}, provider.ResultSessionExpired},
		"refused":                   {old, []string{listRow("IKSIRPF1", old, "SALES", "ERROR")}, ""},
		"refused, then left open":   {old, []string{listRow("IKSIRPF1", old, "SALES", "ERROR"), listRow("IKSIRPF1", old, "SALES", "NEW")}, ""},
		"cancelled in the same row": {old, []string{listRow("IKSIRPF1", old, "CANCEL", "SUCCESS")}, ""},
	} {
		p, _ := newListProvider(t, func(url.Values) (int, string) { return http.StatusOK, listAnswer(tc.rows...) }, lookupReturning(tc.clientRef))
		resp, err := p.GetPaymentStatus(context.Background(), provider.GetPaymentStatusRequest{PaymentID: "IKSIRPF1"})
		if err != nil || resp.Currency != "TRY" || resp.ResultCode != tc.result {
			t.Errorf("%s: %+v, %v; want TRY and %q", name, resp, err, tc.result)
		}
	}
}

func TestRejectedStartStatusResultCode(t *testing.T) {
	clientRef := recentClientRef()
	for code, want := range map[string]provider.ResultCode{
		"GENERAL_ERROR":      "",
		"INSUFFICIENT_FUNDS": provider.ResultInsufficientFunds,
		"UNKNOWN_RESPONSE":   "", // PaymentList has no record of it, so nothing is unknown any more
	} {
		p, _ := newListProvider(t, func(url.Values) (int, string) { return http.StatusOK, noRecordAnswer }, lookupReturning(clientRef))
		p.threeDStartLookup = func(context.Context, string) (provider.LoggedOutcome, error) {
			return provider.LoggedOutcome{Status: "failed", ErrorCode: code}, nil
		}
		resp, err := p.GetPaymentStatus(context.Background(), provider.GetPaymentStatusRequest{PaymentID: clientRef})
		if err != nil || resp.Status != provider.StatusFailed || resp.Currency != "TRY" || resp.ResultCode != want {
			t.Errorf("%s: %+v, %v; want failed, TRY, %q", code, resp, err, want)
		}
	}
}

func TestUnverifiedReturnIsUnknown(t *testing.T) {
	p, _ := newListProvider(t, func(url.Values) (int, string) { return http.StatusOK, noRecordAnswer }, lookupReturning(recentClientRef()))
	resp, err := p.Complete3DPayment(context.Background(), &provider.CallbackState{PaymentID: "IKSIRPF1"}, map[string]string{"status": "SUCCESS"})
	if err != nil || resp.Status != provider.StatusPending || resp.ResultCode != provider.ResultUnknown {
		t.Errorf("unverified return: %+v, %v", resp, err)
	}
}

// PaymentList shows the sale cancelled, which is what the cancel asked for; nothing is sent again.
func TestCancelOfACancelledSaleSucceeds(t *testing.T) {
	clientRef := recentClientRef()
	for name, rows := range map[string][]string{
		"its row turned into a cancel": {listRow("IKSIRPF1", clientRef, "CANCEL", "SUCCESS")},
		"cancelled in a separate row": {
			saleRow("IKSIRPF1", clientRef, "SUCCESS", "28.07.2026 10:16:13", "870.00"),
			listRow("IKSIRPF9", clientRef, "CANCEL", "SUCCESS"),
		},
	} {
		p, s := newOperationProvider(t, answering(http.StatusOK, listAnswer(rows...)), opAnswering(http.StatusOK, `{"responseCode":"2"}`), lookupReturning(clientRef))
		resp, err := p.CancelPayment(context.Background(), provider.CancelRequest{PaymentID: "IKSIRPF1"})
		if err != nil || !resp.Success || resp.Status != provider.StatusCancelled || resp.PaymentID != "IKSIRPF1" || resp.Message == "" {
			t.Errorf("%s: %+v, %v", name, resp, err)
		}
		if n := len(s.sentForms()); n != 0 {
			t.Errorf("%s: %d cancels sent", name, n)
		}
	}
}

func TestStartResultCodes(t *testing.T) {
	providertest.RequireDB(t)
	p, bank := newBankProvider(t)
	for answer, want := range map[string]provider.ResultCode{
		`{"RESPONSE_CODE":2}`: "",
		`{"RESPONSE_CODE":3}`: provider.ResultInsufficientFunds,
		`{"RESPONSE_CODE":5}`: "",
		`{"RESPONSE_CODE":9}`: provider.ResultUnknown,
		`{}`:                  provider.ResultUnknown,
		`maintenance`:         provider.ResultUnknown,
	} {
		bank.Answer(answer)
		if res, err := p.CreatePayment(context.Background(), providertest.PaymentRequest()); err != nil || res.ResultCode != want || res.Amount != 123.45 {
			t.Errorf("%s: %+v, %v; want %q and the amount sent", answer, res, err, want)
		}
	}
	for _, sent := range bank.Requests() {
		if sent.Path != endpointPayment {
			t.Errorf("a payment asked %s", sent.Path)
		}
	}
}
