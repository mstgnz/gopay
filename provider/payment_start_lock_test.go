package provider

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/mstgnz/gopay/infra/config"
)

func TestStartRefusedWhileTheSameReferenceIsStarting(t *testing.T) {
	s, store, p, log := setupRecorded(t)
	store.insertErr = ErrPaymentStartInFlight
	if _, err := s.CreatePayment(recCtx(), recEnv, recProvider, payRequest(true)); !errors.Is(err, ErrPaymentStartInFlight) {
		t.Fatalf("err %v, want ErrPaymentStartInFlight", err)
	}
	if len(p.calls) != 0 {
		t.Errorf("the provider was called: %v", p.calls)
	}
	if len(log.errorCodes) != 1 || log.errorCodes[0] != CodePaymentInProgress {
		t.Errorf("log codes %v", log.errorCodes)
	}
}

func TestConsumerReferenceFallsBack(t *testing.T) {
	for want, r := range map[string]PaymentRequest{
		"id":   {ID: "id", ReferenceID: "ref", ConversationID: "conv"},
		"ref":  {ReferenceID: "ref", ConversationID: "conv"},
		"conv": {ConversationID: "conv"},
		"":     {},
	} {
		if got := consumerReference(r); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func startRecord(t *testing.T, reference string) NewPaymentRecord {
	t.Helper()
	requireTestDB(t)
	if reference != "" {
		t.Cleanup(func() {
			if _, err := config.App().DB.Exec(`DELETE FROM payments WHERE consumer_reference = $1`, reference); err != nil {
				t.Errorf("delete payments: %v", err)
			}
		})
	}
	return NewPaymentRecord{TenantID: 1, Provider: "paycell", Environment: "sandbox", Channel: ChannelCard3D,
		ConsumerReference: reference, Amount: 1, Currency: "TRY", Installment: 1}
}

func TestSimultaneousStartsInsertOne(t *testing.T) {
	rec := startRecord(t, fmt.Sprintf("start-%d", uniqueLogID()))
	store := NewPaymentStore(config.App().DB.DB)
	errs := make(chan error, 8)
	for i := range cap(errs) {
		r := rec
		if i%2 == 1 {
			r.Provider = "nkolay" // the same payment at a second bank is a duplicate too
		}
		go func() { _, err := store.InsertPayment(context.Background(), r); errs <- err }()
	}
	won := 0
	for range cap(errs) {
		if err := <-errs; err == nil {
			won++
		} else if !errors.Is(err, ErrPaymentStartInFlight) {
			t.Error(err)
		}
	}
	if won != 1 {
		t.Errorf("%d starts inserted, want 1", won)
	}
}

func TestStartLockIsScopedAndReleased(t *testing.T) {
	rec := startRecord(t, fmt.Sprintf("start-%d", uniqueLogID()))
	store, ctx := NewPaymentStore(config.App().DB.DB), context.Background()
	first, err := store.InsertPayment(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	other := rec
	other.TenantID = 2
	if _, err := store.InsertPayment(ctx, other); err != nil {
		t.Errorf("another tenant is blocked: %v", err)
	}
	other = rec
	other.Environment = "production"
	if _, err := store.InsertPayment(ctx, other); err != nil {
		t.Errorf("another environment is blocked: %v", err)
	}

	// A row that lost its outcome stops blocking once it is older than any start.
	if _, err := config.App().DB.Exec(`UPDATE payments SET created_at = now() - interval '3 minutes' WHERE id = $1`, first); err != nil {
		t.Fatal(err)
	}
	second, err := store.InsertPayment(ctx, rec)
	if err != nil {
		t.Fatalf("after an abandoned start: %v", err)
	}
	if status, _, code := paymentRow(t, first); status != string(paymentError) || code != "START_ABANDONED" {
		t.Errorf("abandoned row is %q %q", status, code)
	}

	// A start the provider answered, successful or not, does not block a new attempt.
	if err := store.RecordEvent(ctx, second, PaymentEvent{Kind: EventStart, Status: StatusPending, PaymentStatus: StatusPending}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertPayment(ctx, rec); err != nil {
		t.Errorf("after an answered start: %v", err)
	}
}

func TestStartsWithoutAReferenceDoNotBlockEachOther(t *testing.T) {
	rec := startRecord(t, "")
	store := NewPaymentStore(config.App().DB.DB)
	for range 2 {
		id, err := store.InsertPayment(context.Background(), rec)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = config.App().DB.Exec(`DELETE FROM payments WHERE id = $1`, id) })
	}
}
