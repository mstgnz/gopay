package paycell

import (
	"context"
	"net/http"
	"testing"

	"github.com/mstgnz/gopay/provider"
	"github.com/mstgnz/gopay/provider/providertest"
)

func headerAnswer(code string) string {
	return `{"responseHeader":{"transactionId":"T1","responseCode":"` + code + `","responseDescription":"answer"}}`
}

// The sale row is the payment. What was done to it later changes the state only when it succeeded.
func TestStatusReadsTheSaleRow(t *testing.T) {
	sale := provision("SALE", responseCodeSuccess, "10050")
	for name, tc := range map[string]struct {
		rows             []PaycellProvisionListItem
		status           provider.PaymentStatus
		amount, refunded float64
		errorCode        string
		result           provider.ResultCode
	}{
		"paid":                           {rows: []PaycellProvisionListItem{sale}, status: provider.StatusSuccessful, amount: 100.5},
		"declined":                       {rows: []PaycellProvisionListItem{provision("SALE", "4001", "10050")}, status: provider.StatusFailed, errorCode: "4001", result: provider.ResultInsufficientFunds},
		"timed out at the bank":          {rows: []PaycellProvisionListItem{provision("SALE", "3017", "10050")}, status: provider.StatusFailed, errorCode: "3017", result: provider.ResultUnknown},
		"sale row without a code":        {rows: []PaycellProvisionListItem{provision("SALE", "", "10050")}, status: provider.StatusFailed, result: provider.ResultUnknown},
		"processing":                     {rows: []PaycellProvisionListItem{provision("SALE", responseCodeProcessing, "10050")}, status: provider.StatusPending, result: provider.ResultProcessing},
		"reversed":                       {rows: []PaycellProvisionListItem{sale, provision("REVERSE", responseCodeSuccess, "10050")}, status: provider.StatusCancelled, amount: 100.5},
		"reverse listed first":           {rows: []PaycellProvisionListItem{provision("REVERSE", responseCodeSuccess, "10050"), sale}, status: provider.StatusCancelled, amount: 100.5},
		"reversed without its sale":      {rows: []PaycellProvisionListItem{provision("REVERSE", responseCodeSuccess, "10050")}, status: provider.StatusCancelled},
		"reverse refused":                {rows: []PaycellProvisionListItem{sale, provision("REVERSE", "2029", "10050")}, status: provider.StatusSuccessful, amount: 100.5},
		"reverse processing":             {rows: []PaycellProvisionListItem{sale, provision("REVERSE", responseCodeProcessing, "10050")}, status: provider.StatusSuccessful, amount: 100.5},
		"refunded in parts":              {rows: []PaycellProvisionListItem{sale, provision("REFUND", responseCodeSuccess, "2500"), provision("REFUND", responseCodeSuccess, "510")}, status: provider.StatusSuccessful, amount: 100.5, refunded: 30.1},
		"refund refused":                 {rows: []PaycellProvisionListItem{sale, provision("REFUND", "4001", "2500")}, status: provider.StatusSuccessful, amount: 100.5},
		"refund processing":              {rows: []PaycellProvisionListItem{sale, provision("REFUND", responseCodeProcessing, "2500")}, status: provider.StatusSuccessful, amount: 100.5},
		"refund with an unreadable size": {rows: []PaycellProvisionListItem{sale, provision("REFUND", responseCodeSuccess, "2500"), provision("REFUND", responseCodeSuccess, "5.10")}, status: provider.StatusRefunded, amount: 100.5},
		"only a refused refund":          {rows: []PaycellProvisionListItem{provision("REFUND", "4001", "2500")}, status: provider.StatusPending},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := newStatusTestProvider(t, provisionedLogs(), &PaycellInquireResponse{
				ResponseHeader: PaycellResponseHeader{ResponseCode: responseCodeSuccess}, ProvisionList: tc.rows,
			})
			resp, err := getStatus(t, p)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Status != tc.status || resp.Success != (tc.status == provider.StatusSuccessful) || resp.ErrorCode != tc.errorCode || resp.ResultCode != tc.result {
				t.Errorf("status %s success %v code %q result %q, want %s %q %q", resp.Status, resp.Success, resp.ErrorCode, resp.ResultCode, tc.status, tc.errorCode, tc.result)
			}
			if resp.Amount != tc.amount || resp.RefundedAmount != tc.refunded {
				t.Errorf("amount %v refunded %v, want %v %v", resp.Amount, resp.RefundedAmount, tc.amount, tc.refunded)
			}
		})
	}
}

// An inquiry Paycell itself refused says nothing about the sale.
func TestStatusResultCodes(t *testing.T) {
	p, _ := newStatusTestProvider(t, provisionedLogs(), &PaycellInquireResponse{ResponseHeader: PaycellResponseHeader{ResponseCode: "1"}})
	if resp, err := getStatus(t, p); err == nil {
		t.Errorf("refused inquiry: %+v, want an error", resp)
	}
	p, _ = newStatusTestProvider(t, expiredSessionLogs(), nil)
	if resp, err := getStatus(t, p); err != nil || resp.ResultCode != provider.ResultSessionExpired {
		t.Errorf("abandoned 3D: %+v, %v", resp, err)
	}
}

func TestCancelAndRefundResultCodes(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t, provisionLogs())
	for code, want := range map[string]provider.ResultCode{
		responseCodeProcessing:        provider.ResultProcessing,
		responseCodeReverseAfterRecon: provider.ResultUseRefund,
		"3017":                        provider.ResultUnknown,
		"3364":                        provider.ResultUnknown,
		"3383":                        provider.ResultUnknown,
		"":                            provider.ResultUnknown,
		"1":                           "", // the shared contract names the rest
	} {
		bank.Answer(headerAnswer(code))
		if res, err := p.CancelPayment(ctx, provider.CancelRequest{PaymentID: "P1"}); err != nil || res.Success || res.Declined || res.ErrorCode != code || res.ResultCode != want {
			t.Errorf("cancel %s: %+v, %v; want %q", code, res, err, want)
		}
		if res, err := p.RefundPayment(ctx, provider.RefundRequest{PaymentID: "P1", RefundAmount: 1}); err != nil || res.Success || res.Declined || res.ErrorCode != code || res.ResultCode != want {
			t.Errorf("refund %s: %+v, %v; want %q", code, res, err, want)
		}
	}
}

// The sale is already back with the payer, which is what the cancel asked for.
func TestCancelOfAReversedSaleSucceeds(t *testing.T) {
	p, bank := newBankProvider(t, provisionLogs())
	bank.Answer(headerAnswer(responseCodeAlreadyReversed))
	res, err := p.CancelPayment(context.Background(), provider.CancelRequest{PaymentID: "P1"})
	if err != nil || !res.Success || res.Status != provider.StatusCancelled || res.ErrorCode != "" {
		t.Errorf("second cancel: %+v, %v", res, err)
	}
	if res, err := p.RefundPayment(context.Background(), provider.RefundRequest{PaymentID: "P1", RefundAmount: 1}); err != nil || res.Success {
		t.Errorf("a refund answered %s succeeded: %+v, %v", responseCodeAlreadyReversed, res, err)
	}
}

func TestStartResultCodesAndPhone(t *testing.T) {
	ctx := context.Background()
	p, bank := newBankProvider(t, nil)
	bank.On(http.MethodPost, endpointGetCardTokenSecure, `{"header":{"responseCode":"0"},"cardToken":"CARD-TOKEN"}`)
	request := providertest.PaymentRequest()
	for code, want := range map[string]provider.ResultCode{
		"0": "", "4001": provider.ResultInsufficientFunds, "3017": provider.ResultUnknown, "3023": provider.ResultProcessing, "9": "",
		"": provider.ResultUnknown, // an answer without a code is no refusal
	} {
		bank.On(http.MethodPost, endpointProvisionAll, headerAnswer(code))
		for _, phone := range []string{"5550001122", "05550001122", "+90 555 000 11 22"} {
			request.Customer.PhoneNumber = phone
			res, err := p.CreatePayment(ctx, request)
			if err != nil || res.ResultCode != want {
				t.Errorf("card %s from %q: %+v, %v; want %q", code, phone, res, err, want)
			}
			if got := bank.Last(t).JSON(t)["msisdn"]; got != "5550001122" {
				t.Errorf("phone %q was sent as %v", phone, got)
			}
		}
		res, err := p.PayWithSavedCard(ctx, provider.SavedCardPaymentRequest{MSISDN: "5550001122", ProviderCardID: "C", Amount: 1, Currency: "TRY"})
		if err != nil || res.ResultCode != want {
			t.Errorf("saved card %s: %+v, %v; want %q", code, res, err, want)
		}
	}
}
