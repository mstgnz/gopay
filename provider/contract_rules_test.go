package provider

import (
	"context"
	"errors"
	"testing"
)

// storedSale is the payments row "P1" of a 100 TRY sale.
func storedSale(store *fakeStore) {
	store.byID["P1"], store.amount, store.currency = 1, 100, "TRY"
}

// succeededRefund records a refund GoPay closed as done; a nil amount is a whole refund.
func succeededRefund(store *fakeStore, amount *float64) {
	store.ops = append(store.ops, &fakeOperation{target: targetP1, PaymentOperation: PaymentOperation{
		ID: int64(len(store.ops) + 1), Kind: OperationRefund, Amount: amount, Outcome: OutcomeSucceeded,
	}})
}

func TestStartContract(t *testing.T) {
	const page = "<form></form>"
	for name, tc := range map[string]struct {
		use3D  bool
		answer PaymentResponse
		status PaymentStatus
		result ResultCode
	}{
		// Nobody has paid at a 3D start, whatever the provider calls it.
		"3D page reported as successful":  {true, PaymentResponse{Success: true, Status: StatusSuccessful, HTML: page}, StatusPending, ""},
		"3D redirect reported as paid":    {true, PaymentResponse{Success: true, Status: StatusSuccessful, RedirectURL: "https://bank.example"}, StatusPending, ""},
		"3D without a page":               {true, PaymentResponse{Success: true, Status: StatusSuccessful}, StatusPending, ""},
		"3D page":                         {true, PaymentResponse{Success: true, Status: StatusPending, HTML: page}, StatusPending, ""},
		"3D refused":                      {true, PaymentResponse{Status: StatusFailed, ErrorCode: "0005"}, StatusFailed, ResultDeclined},
		"paid":                            {false, PaymentResponse{Success: true, Status: StatusSuccessful}, StatusSuccessful, ""},
		"paid, with a link to its record": {false, PaymentResponse{Success: true, Status: StatusSuccessful, RedirectURL: "https://bank.example"}, StatusSuccessful, ""},
		"a page nobody asked for":         {false, PaymentResponse{Success: true, Status: StatusSuccessful, HTML: page}, StatusPending, ""},
		"refused for a named reason":      {false, PaymentResponse{Status: StatusFailed, ErrorCode: "0051", ResultCode: ResultInsufficientFunds}, StatusFailed, ResultInsufficientFunds},
		"processing":                      {false, PaymentResponse{Status: StatusProcessing}, StatusProcessing, ResultProcessing},
		// A page nobody opened charges nothing, so a refused 3D start is final.
		"3D refused without a reason": {true, PaymentResponse{Status: StatusFailed, ResultCode: ResultUnknown}, StatusFailed, ResultUnknown},
		"outcome unknown":             {false, PaymentResponse{Status: StatusFailed, ErrorCode: "3017", ResultCode: ResultUnknown}, StatusPending, ResultUnknown},
		"bank still working on it":    {false, PaymentResponse{Status: StatusFailed, ErrorCode: "3023", ResultCode: ResultProcessing}, StatusPending, ResultProcessing},
		"a status nobody knows":       {false, PaymentResponse{Status: "weird"}, "weird", ResultUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			s, store, p, _ := setupRecorded(t)
			answer := tc.answer
			p.resp = &answer
			resp, err := s.CreatePayment(recCtx(), recEnv, recProvider, payRequest(tc.use3D))
			if err != nil {
				t.Fatal(err)
			}
			if resp.Status != tc.status || resp.ResultCode != tc.result || resp.Success != tc.answer.Success {
				t.Errorf("success %v status %s result %q, want %v %s %q", resp.Success, resp.Status, resp.ResultCode, tc.answer.Success, tc.status, tc.result)
			}
			if resp.Amount != 1500.5 || resp.Currency != "TRY" {
				t.Errorf("amount %v %q, want the request's", resp.Amount, resp.Currency)
			}
			if tc.status == StatusPending && store.events[1][0].PaymentStatus != StatusPending {
				t.Errorf("an unpaid start was recorded as %s", store.events[1][0].PaymentStatus)
			}
		})
	}
}

// What the bank answers is passed on even when it differs from the request.
func TestContractKeepsTheProvidersOwnMoney(t *testing.T) {
	s, store, p, _ := setupRecorded(t)
	storedSale(store)
	p.resp = &PaymentResponse{Success: true, Status: StatusSuccessful, Amount: 90, Currency: "USD"}
	for name, call := range map[string]func() (*PaymentResponse, error){
		"start": func() (*PaymentResponse, error) {
			return s.CreatePayment(recCtx(), recEnv, recProvider, payRequest(false))
		},
		"status": func() (*PaymentResponse, error) { return statusP1(s) },
	} {
		if resp, err := call(); err != nil || resp.Amount != 90 || resp.Currency != "USD" {
			t.Errorf("%s: %+v, %v", name, resp, err)
		}
	}
}

func statusP1(s *PaymentService) (*PaymentResponse, error) {
	return s.GetPaymentStatus(recCtx(), recEnv, recProvider, GetPaymentStatusRequest{PaymentID: "P1"})
}

func cancelP1(s *PaymentService) (*PaymentResponse, error) {
	return s.CancelPayment(recCtx(), recEnv, recProvider, CancelRequest{PaymentID: "P1"})
}

func TestStatusContract(t *testing.T) {
	part, rest := 40.0, 60.0
	for name, tc := range map[string]struct {
		answer   PaymentResponse
		refunds  []*float64
		status   PaymentStatus
		refunded float64
		result   ResultCode
	}{
		"paid":                          {answer: PaymentResponse{Success: true, Status: StatusSuccessful}, status: StatusSuccessful},
		"partly refunded":               {answer: PaymentResponse{Success: true, Status: StatusSuccessful}, refunds: []*float64{&part}, status: StatusSuccessful, refunded: 40},
		"partly, bank says refunded":    {answer: PaymentResponse{Status: StatusRefunded}, refunds: []*float64{&part}, status: StatusSuccessful, refunded: 40},
		"refunded in two parts":         {answer: PaymentResponse{Success: true, Status: StatusSuccessful}, refunds: []*float64{&part, &rest}, status: StatusRefunded, refunded: 100},
		"refunded whole":                {answer: PaymentResponse{Success: true, Status: StatusSuccessful}, refunds: []*float64{nil}, status: StatusRefunded, refunded: 100},
		"refunded outside GoPay":        {answer: PaymentResponse{Status: StatusRefunded}, status: StatusRefunded},
		"cancelled":                     {answer: PaymentResponse{Success: true, Status: StatusCancelled}, status: StatusCancelled},
		"cancelled after a lost refund": {answer: PaymentResponse{Status: StatusCancelled}, refunds: []*float64{&part}, status: StatusCancelled},
		"failed":                        {answer: PaymentResponse{Status: StatusFailed}, status: StatusFailed, result: ResultDeclined},
		"session expired":               {answer: PaymentResponse{Status: StatusFailed, ResultCode: ResultSessionExpired}, status: StatusFailed, result: ResultSessionExpired},
		"pending":                       {answer: PaymentResponse{Success: true, Status: StatusPending}, status: StatusPending, result: ResultProcessing},
	} {
		t.Run(name, func(t *testing.T) {
			s, store, p, _ := setupRecorded(t)
			storedSale(store)
			for _, amount := range tc.refunds {
				succeededRefund(store, amount)
			}
			answer := tc.answer
			p.resp = &answer
			resp, err := statusP1(s)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Status != tc.status || resp.Success != (tc.status == StatusSuccessful) || resp.ResultCode != tc.result {
				t.Errorf("success %v status %s result %q, want %s %q", resp.Success, resp.Status, resp.ResultCode, tc.status, tc.result)
			}
			if resp.Amount != 100 || resp.Currency != "TRY" || resp.RefundedAmount != tc.refunded {
				t.Errorf("amount %v %q refunded %v, want 100 TRY %v", resp.Amount, resp.Currency, resp.RefundedAmount, tc.refunded)
			}
			if got := store.events[1][0].PaymentStatus; got != tc.status {
				t.Errorf("recorded as %s, want %s", got, tc.status)
			}
		})
	}
}

// A provider that reads its own refunds decides from the bank; GoPay's records may miss one made in its panel.
func TestStatusContractReadsTheBanksRefunds(t *testing.T) {
	recorded := 10.0
	for name, tc := range map[string]struct {
		bank   float64
		status PaymentStatus
	}{
		"none": {0, StatusSuccessful}, "part": {99.99, StatusSuccessful}, "all": {100, StatusRefunded},
	} {
		s, store, p, _ := setupGuarded(t)
		storedSale(store)
		succeededRefund(store, &recorded)
		p.resp = &PaymentResponse{Success: true, Status: StatusSuccessful, RefundedAmount: tc.bank}
		if resp, err := statusP1(s); err != nil || resp.Status != tc.status || resp.RefundedAmount != tc.bank {
			t.Errorf("%s: %+v, %v; want %s and %v", name, resp, err, tc.status, tc.bank)
		}
	}
}

func TestStatusContractWithoutTheNumbersKeepsTheProvidersStatus(t *testing.T) {
	part := 40.0
	for name, prepare := range map[string]func(*fakeStore){
		"refund total unreadable": func(f *fakeStore) { storedSale(f); f.totalErr = errors.New("db down") },
		"sale amount unknown":     func(f *fakeStore) { succeededRefund(f, &part) },
	} {
		s, store, p, _ := setupRecorded(t)
		prepare(store)
		p.resp = &PaymentResponse{Status: StatusRefunded}
		if resp, err := statusP1(s); err != nil || resp.Status != StatusRefunded || resp.Success {
			t.Errorf("%s: %+v, %v; want refunded kept", name, resp, err)
		}
	}
}

// Failed is final for every consumer, so a sale the bank is not sure about never reads as failed.
func TestStatusContractKeepsAnUncertainSaleOpen(t *testing.T) {
	for _, code := range []ResultCode{ResultUnknown, ResultProcessing} {
		s, store, p, _ := setupRecorded(t)
		storedSale(store)
		p.resp = &PaymentResponse{Status: StatusFailed, ResultCode: code}
		resp, err := statusP1(s)
		if err != nil || resp.Success || resp.Status != StatusPending || resp.ResultCode != code {
			t.Errorf("%s: %+v, %v; want pending", code, resp, err)
		}
		for _, ev := range store.events[1] {
			if ev.PaymentStatus == StatusFailed {
				t.Errorf("%s: the payment was recorded as failed", code)
			}
		}
	}
}

func TestCancelContract(t *testing.T) {
	for name, tc := range map[string]struct {
		answer PaymentResponse
		status PaymentStatus
		result ResultCode
	}{
		"done":                         {PaymentResponse{Success: true}, StatusCancelled, ""},
		"refused":                      {PaymentResponse{Status: StatusSuccessful, ErrorCode: "X", Declined: true}, StatusFailed, ResultDeclined},
		"refused for a named reason":   {PaymentResponse{Status: StatusSuccessful, ResultCode: ResultUseRefund}, StatusFailed, ResultUseRefund},
		"outcome unknown":              {PaymentResponse{ResultCode: ResultUnknown}, StatusFailed, ResultUnknown},
		"done with a code left behind": {PaymentResponse{Success: true, ResultCode: ResultUnknown}, StatusCancelled, ""},
	} {
		s, store, p, _ := setupRecorded(t)
		storedSale(store)
		answer := tc.answer
		p.resp = &answer
		resp, err := cancelP1(s)
		if err != nil || resp.Status != tc.status || resp.ResultCode != tc.result || resp.Amount != 100 || resp.Currency != "TRY" || resp.PaymentID != "P1" {
			t.Errorf("%s: %+v, %v; want %s %q 100 TRY P1", name, resp, err, tc.status, tc.result)
		}
	}
}

func TestRefundContract(t *testing.T) {
	for name, tc := range map[string]struct {
		answer RefundResponse
		status string
		result ResultCode
	}{
		"done":                       {RefundResponse{Success: true, Status: "success"}, "refunded", ""},
		"refused":                    {RefundResponse{Status: "error", Declined: true}, "failed", ResultDeclined},
		"refused for a named reason": {RefundResponse{ResultCode: ResultProcessing}, "failed", ResultProcessing},
	} {
		s, store, p, _ := setupRecorded(t)
		storedSale(store)
		answer := tc.answer
		p.refund = &answer
		resp, err := refundP1(s, 40)
		if err != nil || resp.Status != tc.status || resp.ResultCode != tc.result || resp.RefundAmount != 40 || resp.PaymentID != "P1" {
			t.Errorf("%s: %+v, %v; want %s %q 40 P1", name, resp, err, tc.status, tc.result)
		}
	}
}

// The payments row follows the status contract: only what is refunded whole turns it to refunded.
func TestRefundTurnsThePaymentOnlyWhenWhole(t *testing.T) {
	s, store, p, _ := setupRecorded(t)
	storedSale(store)
	want := []PaymentStatus{"", "", StatusRefunded}
	for i, amount := range []float64{40, 59.99, 0.01} {
		p.refund = &RefundResponse{Success: true}
		if _, err := refundP1(s, amount); err != nil {
			t.Fatal(err)
		}
		if ev := store.events[1][i]; ev.Status != StatusRefunded || ev.PaymentStatus != want[i] {
			t.Errorf("refund of %v: event %s, payment %q; want refunded, %q", amount, ev.Status, ev.PaymentStatus, want[i])
		}
	}

	s, store, p, _ = setupRecorded(t)
	storedSale(store)
	store.totalErr = errors.New("db down")
	p.refund = &RefundResponse{Success: true}
	if _, err := refundP1(s, 100); err != nil || store.events[1][0].PaymentStatus != "" {
		t.Errorf("without a readable total the payment turned to %q (%v)", store.events[1][0].PaymentStatus, err)
	}
}

func TestReplayedCancelCarriesTheSale(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	storedSale(store)
	p.err = errors.New("timeout")
	_, _ = cancelP1(s)
	p.err, p.ledger = nil, RefundLedger{Reversed: true}
	resp, err := cancelP1(s)
	if err != nil || resp.Message != "Payment was already cancelled" || resp.Amount != 100 || resp.Currency != "TRY" {
		t.Errorf("replay: %+v, %v", resp, err)
	}
}

func TestCallbackContract(t *testing.T) {
	state := &CallbackState{TenantID: recTenant, Environment: recEnv, PaymentID: "P1", Amount: 75, Currency: "TRY"}
	resp := &PaymentResponse{Status: StatusFailed}
	applyCallbackContract(resp, state)
	if resp.Amount != 75 || resp.Currency != "TRY" || resp.ResultCode != ResultDeclined {
		t.Errorf("rejected: %+v", resp)
	}
	resp = &PaymentResponse{Status: StatusFailed, ErrorCode: "3017", ResultCode: ResultUnknown}
	applyCallbackContract(resp, state)
	if resp.Status != StatusPending || resp.ResultCode != ResultUnknown || resp.ErrorCode != "3017" {
		t.Errorf("outcome unknown: %+v", resp)
	}
	resp = &PaymentResponse{Success: true, Status: StatusSuccessful, Amount: 80, RedirectURL: "https://shop.example"}
	applyCallbackContract(resp, state)
	if resp.Status != StatusSuccessful || resp.Amount != 80 || resp.ResultCode != "" {
		t.Errorf("paid: %+v", resp)
	}
}

// An error is not an answer about the payment, so the contract leaves what came with it alone.
func TestContractLeavesErrorsAlone(t *testing.T) {
	s, _, p, _ := setupRecorded(t)
	p.err = errors.New("timeout")
	for name, call := range map[string]func() (*PaymentResponse, error){
		"start": func() (*PaymentResponse, error) {
			return s.CreatePayment(recCtx(), recEnv, recProvider, payRequest(true))
		},
		"status": func() (*PaymentResponse, error) { return statusP1(s) },
		"cancel": func() (*PaymentResponse, error) { return cancelP1(s) },
	} {
		if resp, err := call(); err == nil || resp != nil {
			t.Errorf("%s: %+v, %v", name, resp, err)
		}
	}
	if resp, err := s.RefundPayment(context.WithoutCancel(recCtx()), recEnv, recProvider, RefundRequest{PaymentID: "P2", RefundAmount: 1}); err == nil || resp != nil {
		t.Errorf("refund: %+v, %v", resp, err)
	}
}
