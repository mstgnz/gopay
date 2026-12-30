package provider

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

// ledgerProvider is a provider that can read its refunds back from the bank.
type ledgerProvider struct {
	scriptedProvider
	ledger      RefundLedger
	ledgerErr   error
	ledgerCalls int
	onLedger    func()        // when set, runs during every ledger read
	release     chan struct{} // when set, a refund waits for it and succeeds
}

func (p *ledgerProvider) RefundPayment(ctx context.Context, r RefundRequest) (*RefundResponse, error) {
	if p.release == nil {
		return p.scriptedProvider.RefundPayment(ctx, r)
	}
	<-p.release
	return &RefundResponse{Success: true}, nil
}

func (p *ledgerProvider) Clone() PaymentProvider { return p }

func (p *ledgerProvider) RefundLedger(context.Context, string, int64) (RefundLedger, error) {
	p.ledgerCalls++
	if p.onLedger != nil {
		p.onLedger()
	}
	return p.ledger, p.ledgerErr
}

// setupGuarded is a service over a ledger-capable provider and a payments row for "P1".
func setupGuarded(t *testing.T) (*PaymentService, *fakeStore, *ledgerProvider, *recLogger) {
	t.Helper()
	p := &ledgerProvider{}
	GetProviderCache().Set(recTenant, recProvider, recEnv, p)
	t.Cleanup(func() { GetProviderCache().Delete(recTenant, recProvider, recEnv) })
	store, log := newFakeStore(), &recLogger{}
	store.byID["P1"] = 1
	return NewPaymentService(log, store), store, p, log
}

var targetP1 = OperationTarget{PaymentRowID: 1, PaymentKey: PaymentKey{
	TenantID: recTenant, Provider: recProvider, Environment: recEnv, ProviderPaymentID: "P1",
}}

func refundP1(s *PaymentService, amount float64) (*RefundResponse, error) {
	return s.RefundPayment(recCtx(), recEnv, recProvider, RefundRequest{PaymentID: "P1", RefundAmount: amount})
}

func refundCalls(p *ledgerProvider) int {
	n := 0
	for _, c := range p.calls {
		if c == "refund" || c == "cancel" {
			n++
		}
	}
	return n
}

func outcomes(store *fakeStore) []OperationOutcome {
	var out []OperationOutcome
	for _, op := range store.ops {
		out = append(out, op.Outcome)
	}
	return out
}

func TestRefundIsRecordedAsAnOperation(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	p.refund = &RefundResponse{Success: true, PaymentID: "P1"}

	if _, err := refundP1(s, 100); err != nil {
		t.Fatal(err)
	}
	if len(store.ops) != 1 || store.ops[0].Outcome != OutcomeSucceeded || *store.ops[0].Amount != 100 {
		t.Fatalf("operations %+v", store.ops)
	}

	// A non-success answer may be "still processing" (Paycell 3023) rather than a decline, so it is
	// left for the ledger to settle.
	p.refund = &RefundResponse{Success: false, ErrorCode: "3023"}
	if _, err := refundP1(s, 50); err != nil {
		t.Fatal(err)
	}
	if got := outcomes(store); len(got) != 2 || got[1] != OutcomeUnknown {
		t.Fatalf("a non-success answer closed as %v, want unknown", got)
	}
}

// A retry seconds after the call may come before the ledger lists it; only a landed refund is
// certain then, so "not landed" waits until the operation has aged.
func TestImmediateRetryOfAnUnlandedRefundWaits(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	p.refund = &RefundResponse{Success: false, ErrorCode: "3023"}
	_, _ = refundP1(s, 100)

	p.ledger = RefundLedger{RefundedMinor: 0}
	if _, err := refundP1(s, 100); !errors.Is(err, ErrOperationInFlight) {
		t.Fatalf("immediate retry: err %v, want ErrOperationInFlight", err)
	}
	if refundCalls(p) != 1 {
		t.Fatalf("bank calls %d, want 1", refundCalls(p))
	}

	store.ops[0].Aged = true
	p.refund = &RefundResponse{Success: true}
	if resp, err := refundP1(s, 100); err != nil || !resp.Success || refundCalls(p) != 2 {
		t.Fatalf("aged retry: %+v, %v, bank calls %d", resp, err, refundCalls(p))
	}
}

// What the provider refuses before sending anything is closed at once, so the payment stays usable.
func TestOperationThatWasNotSentDoesNotBlockThePayment(t *testing.T) {
	for name, err := range map[string]error{
		"refused before the call": NotSent(errors.New("amount required")),
		"never connected":         fmt.Errorf("dial: %w", ErrProviderUnreachable),
		"provider refusal":        &ProviderRefusal{Code: "5093"},
	} {
		t.Run(name, func(t *testing.T) {
			s, store, p, _ := setupGuarded(t)
			p.err = err
			if _, got := refundP1(s, 0); !errors.Is(got, err) {
				t.Fatalf("err %v, want the provider's own", got)
			}
			if got := outcomes(store); len(got) != 1 || got[0] != OutcomeRefused {
				t.Fatalf("operations %v, want one refused", got)
			}
			p.err, p.refund = nil, &RefundResponse{Success: true}
			if _, err := refundP1(s, 25); err != nil {
				t.Fatalf("next refund: %v", err)
			}
		})
	}
}

func TestDeclinedAnswerClosesTheOperation(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	p.refund = &RefundResponse{ErrorCode: "0411", Declined: true}
	p.resp = &PaymentResponse{ErrorCode: "0211", Declined: true}
	if _, err := refundP1(s, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CancelPayment(recCtx(), recEnv, recProvider, CancelRequest{PaymentID: "P1"}); err != nil {
		t.Fatal(err)
	}
	if got := outcomes(store); len(got) != 2 || got[0] != OutcomeRefused || got[1] != OutcomeRefused {
		t.Errorf("operations %v, want both refused", got)
	}
}

func TestAmountThatRoundsToZeroIsRefused(t *testing.T) {
	for _, amount := range []float64{0.004, -5} {
		s, store, p, _ := setupGuarded(t)
		if _, err := refundP1(s, amount); !errors.Is(err, ErrInvalidRequest) || refundCalls(p) != 0 || len(store.ops) != 0 {
			t.Errorf("%v: err %v, bank calls %d, operations %d", amount, err, refundCalls(p), len(store.ops))
		}
	}
}

// The case the guard exists for: the first refund reached the bank but GoPay answered with an error,
// and the consumer retries. The bank's ledger shows it landed, so nothing is sent again.
func TestRetriedRefundThatLandedIsNotSentTwice(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	p.err = errors.New("read timeout")
	if _, err := refundP1(s, 100); err == nil {
		t.Fatal("want the provider error")
	}
	if got := outcomes(store); len(got) != 1 || got[0] != OutcomeUnknown {
		t.Fatalf("a failed call closed as %v, want unknown", got)
	}

	p.err = nil
	p.ledger = RefundLedger{RefundedMinor: 10000} // 100.00 TRY landed
	resp, err := refundP1(s, 100)
	if err != nil || resp == nil || !resp.Success {
		t.Fatalf("retry: %+v, %v; want the earlier refund reported as done", resp, err)
	}
	if refundCalls(p) != 1 {
		t.Fatalf("the bank was asked to refund %d times, want 1", refundCalls(p))
	}
	if got := outcomes(store); len(got) != 1 || got[0] != OutcomeSucceeded {
		t.Errorf("operations %v, want the unknown one settled as succeeded", got)
	}
}

func TestRetriedRefundThatDidNotLandIsSent(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	p.err = errors.New("connection reset")
	_, _ = refundP1(s, 100)
	store.ops[0].Aged = true

	p.err = nil
	p.ledger = RefundLedger{RefundedMinor: 0}
	p.refund = &RefundResponse{Success: true, PaymentID: "P1"}
	if resp, err := refundP1(s, 100); err != nil || !resp.Success {
		t.Fatalf("retry: %+v, %v", resp, err)
	}
	if refundCalls(p) != 2 {
		t.Errorf("bank calls %d, want 2", refundCalls(p))
	}
	if got := outcomes(store); len(got) != 2 || got[0] != OutcomeRefused || got[1] != OutcomeSucceeded {
		t.Errorf("operations %v, want the first refused and the retry succeeded", got)
	}
}

// A landed refund of a different amount is a new request: the earlier one is settled and the new one sent.
func TestNewRefundAfterALandedOneIsSent(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	p.err = errors.New("timeout")
	_, _ = refundP1(s, 100)

	p.err = nil
	p.ledger = RefundLedger{RefundedMinor: 10000}
	p.refund = &RefundResponse{Success: true}
	if _, err := refundP1(s, 40); err != nil {
		t.Fatal(err)
	}
	if refundCalls(p) != 2 || len(store.ops) != 2 || store.ops[0].Outcome != OutcomeSucceeded {
		t.Errorf("calls %d, operations %v", refundCalls(p), outcomes(store))
	}
}

func TestUnresolvableRefundBlocksTheNextOne(t *testing.T) {
	for name, ledger := range map[string]struct {
		led RefundLedger
		err error
	}{
		"ledger does not match": {led: RefundLedger{RefundedMinor: 5000}},
		"ledger unreadable":     {err: errors.New("paycell 3023")},
	} {
		t.Run(name, func(t *testing.T) {
			s, store, p, log := setupGuarded(t)
			p.err = errors.New("timeout")
			_, _ = refundP1(s, 100)

			p.err, p.ledger, p.ledgerErr = nil, ledger.led, ledger.err
			if _, err := refundP1(s, 100); !errors.Is(err, ErrOperationUnresolved) {
				t.Fatalf("err %v, want ErrOperationUnresolved", err)
			}
			if refundCalls(p) != 1 {
				t.Errorf("bank calls %d, want 1", refundCalls(p))
			}
			if got := outcomes(store); len(got) != 1 || got[0] != OutcomeUnknown {
				t.Errorf("operations %v, want the unknown one left open", got)
			}
			if last := log.errorCodes[len(log.errorCodes)-1]; last != "REFUND_REFUSED" {
				t.Errorf("log row closed with %q", last)
			}
		})
	}
}

func TestRefundWhileAnotherIsRunningIsRefused(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	if _, err := store.OpenOperation(recCtx(), targetP1, OperationRefund, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := refundP1(s, 100); !errors.Is(err, ErrOperationInFlight) {
		t.Fatalf("err %v, want ErrOperationInFlight", err)
	}
	if refundCalls(p) != 0 || p.ledgerCalls != 0 {
		t.Errorf("bank calls %d, ledger reads %d; want none", refundCalls(p), p.ledgerCalls)
	}
}

// A pending operation that outlived every timeout lost its close; it is settled like an unknown one.
func TestStalePendingOperationIsSettledFromTheLedger(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	amount := 100.0
	if _, err := store.OpenOperation(recCtx(), targetP1, OperationRefund, &amount, 0); err != nil {
		t.Fatal(err)
	}
	store.ops[0].Aged, store.ops[0].RefundedBefore = true, new(int64)
	p.ledger = RefundLedger{RefundedMinor: 10000}

	if resp, err := refundP1(s, 100); err != nil || !resp.Success || refundCalls(p) != 0 {
		t.Fatalf("resp %+v, err %v, bank calls %d; want a replay", resp, err, refundCalls(p))
	}
}

func TestRefundThatCannotBeRecordedIsNotSent(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	store.opErr = errors.New("db down")
	if _, err := refundP1(s, 100); !errors.Is(err, ErrOperationNotRecorded) {
		t.Fatalf("err %v, want ErrOperationNotRecorded", err)
	}
	if refundCalls(p) != 0 {
		t.Errorf("the bank was called without a record")
	}

	store.opErr, store.findErr = nil, errors.New("db down")
	if _, err := refundP1(s, 100); !errors.Is(err, ErrOperationNotRecorded) || refundCalls(p) != 0 {
		t.Errorf("payment lookup failure: err %v, bank calls %d", err, refundCalls(p))
	}
}

func TestCancelThatLandedIsNotSentTwice(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	p.err = errors.New("timeout")
	if _, err := s.CancelPayment(recCtx(), recEnv, recProvider, CancelRequest{PaymentID: "P1"}); err == nil {
		t.Fatal("want the provider error")
	}

	p.err = nil
	p.ledger = RefundLedger{Reversed: true}
	resp, err := s.CancelPayment(recCtx(), recEnv, recProvider, CancelRequest{PaymentID: "P1"})
	if err != nil || !resp.Success || resp.Status != StatusCancelled {
		t.Fatalf("retry: %+v, %v", resp, err)
	}
	if refundCalls(p) != 1 || store.ops[0].Outcome != OutcomeSucceeded {
		t.Errorf("bank calls %d, operations %v", refundCalls(p), outcomes(store))
	}
}

// A provider that cannot read its refunds back is guarded too: a lost answer blocks the payment until
// the operation is closed by hand, whatever its age.
func TestLostAnswerWithoutALedgerBlocksThePayment(t *testing.T) {
	s, store, p, _ := setupRecorded(t)
	store.byID["P1"] = 1
	p.err = errors.New("read timeout")
	_, _ = refundP1(s, 100)
	store.ops[0].Aged = true

	p.err, p.refund, p.resp = nil, &RefundResponse{Success: true}, &PaymentResponse{Success: true}
	if _, err := refundP1(s, 100); !errors.Is(err, ErrOperationUnresolved) {
		t.Errorf("refund: err %v, want ErrOperationUnresolved", err)
	}
	if _, err := s.CancelPayment(recCtx(), recEnv, recProvider, CancelRequest{PaymentID: "P1"}); !errors.Is(err, ErrOperationUnresolved) {
		t.Errorf("cancel: err %v, want ErrOperationUnresolved", err)
	}
	if len(p.calls) != 1 {
		t.Errorf("provider calls %v, want the first refund only", p.calls)
	}

	store.ops[0].Outcome = OutcomeRefused // closed by hand
	if _, err := refundP1(s, 100); err != nil || len(p.calls) != 2 {
		t.Errorf("after closing: err %v, calls %v", err, p.calls)
	}
}

func TestPaymentWithoutARowIsGuardedByItsReference(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	p.err = errors.New("read timeout")
	old := RefundRequest{PaymentID: "OLD", RefundAmount: 10}
	_, _ = s.RefundPayment(recCtx(), recEnv, recProvider, old)

	p.err, p.ledger = nil, RefundLedger{RefundedMinor: 1000}
	resp, err := s.RefundPayment(recCtx(), recEnv, recProvider, old)
	if err != nil || !resp.Success || refundCalls(p) != 1 || store.ops[0].target.PaymentRowID != 0 {
		t.Errorf("retry: %+v, %v, bank calls %d; want a replay", resp, err, refundCalls(p))
	}
}

// The bank may hold a refund GoPay never recorded: one made in its panel, or before the payments table.
// A lost refund of the same amount must not be taken for it, or the payer never gets the money.
func TestLostRefundIsNotMistakenForAnUnrecordedOne(t *testing.T) {
	for _, landed := range []bool{false, true} {
		t.Run(fmt.Sprintf("landed %v", landed), func(t *testing.T) {
			s, store, p, _ := setupGuarded(t)
			p.ledger = RefundLedger{RefundedMinor: 10000} // refunded in the bank's panel
			p.err = errors.New("read timeout")
			_, _ = refundP1(s, 100)
			store.ops[0].Aged = true
			if landed {
				p.ledger.RefundedMinor = 20000
			}

			p.err, p.refund = nil, &RefundResponse{Success: true}
			resp, err := refundP1(s, 100)
			if err != nil || !resp.Success {
				t.Fatalf("retry: %+v, %v", resp, err)
			}
			wantCalls, wantFirst := 2, OutcomeRefused
			if landed {
				wantCalls, wantFirst = 1, OutcomeSucceeded
			}
			if refundCalls(p) != wantCalls || store.ops[0].Outcome != wantFirst {
				t.Errorf("bank calls %d, operations %v; want %d and the first %s", refundCalls(p), outcomes(store), wantCalls, wantFirst)
			}
		})
	}
}

// Without a trustworthy total before the refund, the refund goes out but a lost answer is not guessed.
func TestUnknownTotalBeforeARefundLeavesALostAnswerUnresolved(t *testing.T) {
	for name, prepare := range map[string]func(*fakeStore, *ledgerProvider){
		"ledger unreadable": func(_ *fakeStore, p *ledgerProvider) { p.ledgerErr = errors.New("inquire failed") },
		"ledger behind GoPay": func(f *fakeStore, _ *ledgerProvider) {
			amount := 100.0
			f.ops = append(f.ops, &fakeOperation{target: targetP1, PaymentOperation: PaymentOperation{ID: 1, Kind: OperationRefund, Amount: &amount, Outcome: OutcomeSucceeded}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, store, p, _ := setupGuarded(t)
			prepare(store, p)
			p.err = errors.New("read timeout")
			_, _ = refundP1(s, 100)
			if refundCalls(p) != 1 {
				t.Fatalf("bank calls %d, want the refund to be sent", refundCalls(p))
			}
			store.ops[len(store.ops)-1].Aged = true

			p.err, p.ledgerErr, p.ledger = nil, nil, RefundLedger{RefundedMinor: 10000}
			if _, err := refundP1(s, 100); !errors.Is(err, ErrOperationUnresolved) || refundCalls(p) != 1 {
				t.Errorf("err %v, bank calls %d; want ErrOperationUnresolved and no second call", err, refundCalls(p))
			}
		})
	}
}

func TestRequestThatEndsDuringTheLedgerReadSendsNothing(t *testing.T) {
	s, store, p, _ := setupGuarded(t)
	ctx, cancel := context.WithCancel(recCtx())
	p.onLedger = cancel
	if _, err := s.RefundPayment(ctx, recEnv, recProvider, RefundRequest{PaymentID: "P1", RefundAmount: 5}); !errors.Is(err, ErrOperationNotRecorded) {
		t.Errorf("err %v, want ErrOperationNotRecorded", err)
	}
	if got := outcomes(store); refundCalls(p) != 0 || len(got) != 1 || got[0] != OutcomeRefused {
		t.Errorf("bank calls %d, operations %v; want none sent and the operation closed", refundCalls(p), got)
	}
}

// Many identical refunds at once reach the bank once.
func TestSimultaneousRefundsSendOne(t *testing.T) {
	s, _, p, _ := setupGuarded(t)
	store := &lockedStore{fakeStore: newFakeStore()}
	s.recorder.store = store
	s.logger = &fakeLogger{failLog: true} // recLogger is not safe for simultaneous calls
	p.release = make(chan struct{})

	const callers = 8
	errs := make(chan error, callers)
	for range callers {
		go func() { _, err := refundP1(s, 10); errs <- err }()
	}
	for range callers - 1 {
		if err := <-errs; !errors.Is(err, ErrOperationInFlight) {
			t.Errorf("err %v, want ErrOperationInFlight", err)
		}
	}
	close(p.release)
	if err := <-errs; err != nil {
		t.Errorf("the winner failed: %v", err)
	}
	if got := outcomes(store.fakeStore); len(got) != 1 || got[0] != OutcomeSucceeded {
		t.Errorf("operations %v, want one", got)
	}
}

// lockedStore makes the fake store's operation methods atomic, as the database does.
type lockedStore struct {
	mu sync.Mutex
	*fakeStore
}

func (l *lockedStore) OpenOperation(ctx context.Context, target OperationTarget, kind string, amount *float64, logID int64) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeStore.OpenOperation(ctx, target, kind, amount, logID)
}

func (l *lockedStore) CloseOperation(ctx context.Context, id int64, outcome OperationOutcome) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeStore.CloseOperation(ctx, id, outcome)
}

func (l *lockedStore) SucceededRefundTotal(ctx context.Context, target OperationTarget) (RefundTotal, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeStore.SucceededRefundTotal(ctx, target)
}

func (l *lockedStore) RecordRefundedBefore(ctx context.Context, id, refundedMinor int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeStore.RecordRefundedBefore(ctx, id, refundedMinor)
}

func (l *lockedStore) UnsettledOperation(ctx context.Context, target OperationTarget) (*PaymentOperation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeStore.UnsettledOperation(ctx, target)
}
