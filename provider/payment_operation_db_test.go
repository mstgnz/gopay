package provider

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/mstgnz/gopay/infra/config"
)

func paymentWithOperations(t *testing.T) (*SQLPaymentStore, OperationTarget) {
	t.Helper()
	requireTestDB(t)
	store := NewPaymentStore(config.App().DB.DB)
	row := insertTestPayment(t, store, 1, uniqueLogID())
	t.Cleanup(func() { // before the payment's own cleanup: the FK is RESTRICT
		if _, err := config.App().DB.Exec(`DELETE FROM payment_operations WHERE payment_id = $1`, row); err != nil {
			t.Errorf("delete operations: %v", err)
		}
	})
	return store, OperationTarget{PaymentRowID: row, PaymentKey: PaymentKey{
		TenantID: 1, Provider: "paycell", Environment: "sandbox", ProviderPaymentID: fmt.Sprintf("op-%d", uniqueLogID()),
	}}
}

// The partial unique index is what serializes two cancels or refunds of one payment.
func TestOperationStoreAllowsOneOpenOperation(t *testing.T) {
	store, row := paymentWithOperations(t)
	ctx := context.Background()
	amount := 5.0

	first, err := store.OpenOperation(ctx, row, OperationRefund, &amount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenOperation(ctx, row, OperationCancel, nil, 0); !errors.Is(err, ErrOperationInFlight) {
		t.Fatalf("second open: err %v, want ErrOperationInFlight", err)
	}
	if open, err := store.UnsettledOperation(ctx, row); err != nil || open == nil || open.RefundedBefore != nil {
		t.Fatalf("before the ledger read: %+v, %v", open, err)
	}
	if err := store.RecordRefundedBefore(ctx, first, 1250); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseOperation(ctx, first, OutcomeUnknown); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordRefundedBefore(ctx, first, 0); err == nil {
		t.Error("the total before a refund changed after its call ended")
	}
	if _, err := store.OpenOperation(ctx, row, OperationRefund, &amount, 0); !errors.Is(err, ErrOperationInFlight) {
		t.Fatalf("open beside an unknown one: err %v, want ErrOperationInFlight", err)
	}

	open, err := store.UnsettledOperation(ctx, row)
	if err != nil || open == nil || open.ID != first || open.Outcome != OutcomeUnknown || open.Aged || *open.Amount != 5 || open.RefundedBefore == nil || *open.RefundedBefore != 1250 {
		t.Fatalf("unsettled %+v, %v", open, err)
	}

	if err := store.CloseOperation(ctx, first, OutcomeSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseOperation(ctx, first, OutcomeRefused); err == nil {
		t.Error("a closed operation was closed again")
	}
	if open, err := store.UnsettledOperation(ctx, row); err != nil || open != nil {
		t.Fatalf("after close: %+v, %v", open, err)
	}
	second, err := store.OpenOperation(ctx, row, OperationRefund, &amount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CloseOperation(ctx, second, OutcomeSucceeded); err != nil {
		t.Fatal(err)
	}
	if total, err := store.SucceededRefundTotal(ctx, row); err != nil || total != (RefundTotal{Amount: 10}) {
		t.Errorf("refund total %+v, %v; want 10", total, err)
	}

	whole, err := store.OpenOperation(ctx, row, OperationRefund, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total, err := store.SucceededRefundTotal(ctx, row); err != nil || total.Whole {
		t.Errorf("an open whole refund counts as done: %+v, %v", total, err)
	}
	if err := store.CloseOperation(ctx, whole, OutcomeSucceeded); err != nil {
		t.Fatal(err)
	}
	if total, err := store.SucceededRefundTotal(ctx, row); err != nil || total != (RefundTotal{Amount: 10, Whole: true}) {
		t.Errorf("refund total %+v, %v; want 10 and whole", total, err)
	}
}

func TestOperationStoreMarksAStalePendingOperation(t *testing.T) {
	store, row := paymentWithOperations(t)
	ctx := context.Background()
	id, err := store.OpenOperation(ctx, row, OperationCancel, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.App().DB.Exec(`UPDATE payment_operations SET updated_at = now() - interval '3 minutes' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	open, err := store.UnsettledOperation(ctx, row)
	if err != nil || open == nil || !open.Aged || open.Amount != nil {
		t.Fatalf("unsettled %+v, %v; want an aged cancel", open, err)
	}
}

// The ledger compares minor units; a sub-kuruş amount is stored as the kuruş sent to the bank.
func TestOperationStoreKeepsTheMinorUnitsSent(t *testing.T) {
	store, row := paymentWithOperations(t)
	ctx := context.Background()
	amount := 10.005 // float64 10.00499..., sent as 1000
	id, err := store.OpenOperation(ctx, row, OperationRefund, &amount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CloseOperation(ctx, id, OutcomeSucceeded); err != nil {
		t.Fatal(err)
	}
	if total, err := store.SucceededRefundTotal(ctx, row); err != nil || MinorUnits(total.Amount) != MinorUnits(amount) {
		t.Errorf("stored %v (%d kuruş), sent %d kuruş; %v", total, MinorUnits(total.Amount), MinorUnits(amount), err)
	}
}

// Without a payments row the reference serializes, within one tenant, provider and environment only.
func TestOperationStoreGuardsByReference(t *testing.T) {
	store, target := paymentWithOperations(t)
	ctx := context.Background()
	row := target.PaymentRowID
	target.PaymentRowID = 0
	t.Cleanup(func() {
		if _, err := config.App().DB.Exec(`DELETE FROM payment_operations WHERE reference = $1`, target.ProviderPaymentID); err != nil {
			t.Errorf("delete operations: %v", err)
		}
	})
	amount := 3.0
	id, err := store.OpenOperation(ctx, target, OperationRefund, &amount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenOperation(ctx, target, OperationCancel, nil, 0); !errors.Is(err, ErrOperationInFlight) {
		t.Fatalf("second open: err %v, want ErrOperationInFlight", err)
	}
	if open, err := store.UnsettledOperation(ctx, target); err != nil || open == nil || open.ID != id {
		t.Fatalf("unsettled %+v, %v", open, err)
	}

	for name, change := range map[string]func(*OperationTarget){
		"tenant":      func(o *OperationTarget) { o.TenantID = 2 },
		"provider":    func(o *OperationTarget) { o.Provider = "nkolay" },
		"environment": func(o *OperationTarget) { o.Environment = "production" },
	} {
		other := target
		change(&other)
		if open, err := store.UnsettledOperation(ctx, other); err != nil || open != nil {
			t.Errorf("another %s sees the operation: %+v, %v", name, open, err)
		}
		if _, err := store.OpenOperation(ctx, other, OperationRefund, &amount, 0); err != nil {
			t.Errorf("another %s is blocked: %v", name, err)
		}
	}

	if err := store.CloseOperation(ctx, id, OutcomeSucceeded); err != nil {
		t.Fatal(err)
	}
	if total, err := store.SucceededRefundTotal(ctx, target); err != nil || total != (RefundTotal{Amount: 3}) {
		t.Errorf("refund total %+v, %v; want 3", total, err)
	}

	unknown := target
	unknown.Provider = "no-such-provider"
	if _, err := store.OpenOperation(ctx, unknown, OperationRefund, &amount, 0); err == nil {
		t.Error("an operation without a provider or payments row was recorded")
	}

	// A row the previous release wrote carries the payments row only; it still blocks.
	if _, err := config.App().DB.Exec(`INSERT INTO payment_operations (payment_id, kind, outcome) VALUES ($1, 'cancel', 'unknown')`, row); err != nil {
		t.Fatal(err)
	}
	target.PaymentRowID = row
	if open, err := store.UnsettledOperation(ctx, target); err != nil || open == nil || open.Kind != OperationCancel {
		t.Errorf("previous release's row: %+v, %v", open, err)
	}
	if _, err := store.OpenOperation(ctx, target, OperationRefund, &amount, 0); !errors.Is(err, ErrOperationInFlight) {
		t.Errorf("open beside it: err %v, want ErrOperationInFlight", err)
	}
}

func TestSimultaneousOperationsOpenOne(t *testing.T) {
	store, target := paymentWithOperations(t)
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() {
			_, err := store.OpenOperation(context.Background(), target, OperationCancel, nil, 0)
			errs <- err
		}()
	}
	won := 0
	for range cap(errs) {
		if err := <-errs; err == nil {
			won++
		} else if !errors.Is(err, ErrOperationInFlight) {
			t.Error(err)
		}
	}
	if won != 1 {
		t.Errorf("%d operations opened, want 1", won)
	}
}
