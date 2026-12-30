package provider

import (
	"context"
	"errors"
	"time"

	"github.com/mstgnz/gopay/infra/logger"
)

// RefundLedger is what the provider itself recorded as returned for a payment.
type RefundLedger struct {
	RefundedMinor int64 // successful refunds, in minor units
	Reversed      bool  // a successful cancel
}

// RefundLedgerReader is implemented by providers that can read a payment's refunds and cancel back
// from the bank, so GoPay settles a lost answer itself. For every other provider a lost answer blocks
// the payment's cancels and refunds until someone checks the bank and closes the operation.
type RefundLedgerReader interface {
	RefundLedger(ctx context.Context, paymentID string, logID int64) (RefundLedger, error)
}

// beginOperation opens a cancel or refund before the provider call, for every provider. replay reports
// that an earlier, identical operation already reached the bank, so nothing is to be sent.
func (r paymentRecorder) beginOperation(ctx context.Context, p any, key PaymentKey, kind string, amount *float64, logID int64) (opID int64, replay bool, err error) {
	if key.ProviderPaymentID == "" {
		return 0, false, invalid("payment id is required")
	}
	if amount != nil && MinorUnits(*amount) <= 0 {
		return 0, false, invalid("refund amount must be at least 0.01")
	}
	store := r.store
	if store == nil {
		return 0, false, operationNotRecorded(key, "payment store", errors.New("no payment store"))
	}

	target := OperationTarget{PaymentKey: key}
	row, err := store.FindPayment(ctx, key)
	if err != nil && !errors.Is(err, ErrPaymentRowNotFound) {
		return 0, false, operationNotRecorded(key, "payment lookup", err)
	}
	target.PaymentRowID = row.ID

	open, err := store.UnsettledOperation(ctx, target)
	if err != nil {
		return 0, false, operationNotRecorded(key, "open operation lookup", err)
	}
	if open != nil {
		if open.Outcome == OutcomePending && !open.Aged {
			return 0, false, ErrOperationInFlight
		}
		ledger, ok := p.(RefundLedgerReader)
		if !ok {
			return 0, false, operationUnresolved(key, open, "the provider's refunds cannot be read")
		}
		landed, err := settleOperation(ctx, ledger, store, target, open, logID)
		if err != nil {
			return 0, false, err
		}
		if landed && open.Kind == kind && sameAmount(open.Amount, amount) {
			return 0, true, nil
		}
	}

	opID, err = store.OpenOperation(ctx, target, kind, amount, logID)
	if errors.Is(err, ErrOperationInFlight) {
		return 0, false, err
	}
	if err != nil {
		return 0, false, operationNotRecorded(key, "open operation", err)
	}
	if ledger, ok := p.(RefundLedgerReader); ok && kind == OperationRefund && amount != nil {
		r.recordRefundedBefore(ctx, ledger, target, opID, logID)
		if err := ctx.Err(); err != nil { // the request ended during the read and nothing was sent
			r.finishOperation(ctx, key.Provider, opID, OutcomeRefused)
			return 0, false, operationNotRecorded(key, "ledger read", err)
		}
	}
	return opID, false, nil
}

// ledgerBeforeTimeout bounds the ledger read before a refund, so the refund keeps most of the request's time.
const ledgerBeforeTimeout = 10 * time.Second

// recordRefundedBefore stores what the bank has returned so far, read while the operation holds the
// payment. GoPay's own total cannot stand in for it: a refund made in the bank's panel is not in there.
// Without it the refund is still sent, but a lost answer then has to be settled by hand.
func (r paymentRecorder) recordRefundedBefore(ctx context.Context, ledger RefundLedgerReader, target OperationTarget, opID, logID int64) {
	err := func() error {
		ctx, cancel := context.WithTimeout(ctx, ledgerBeforeTimeout)
		defer cancel()
		led, err := ledger.RefundLedger(ctx, target.ProviderPaymentID, logID)
		if err != nil {
			return err
		}
		recorded, err := r.store.SucceededRefundTotal(ctx, target)
		if err != nil {
			return err
		}
		if led.RefundedMinor < MinorUnits(recorded.Amount) {
			return errors.New("the ledger does not list every recorded refund yet")
		}
		return r.store.RecordRefundedBefore(ctx, opID, led.RefundedMinor)
	}()
	if err != nil {
		logger.Warn("Refund total before a refund is not known", logger.LogContext{
			Provider: target.Provider,
			Fields:   map[string]any{"payment_id": target.ProviderPaymentID, "operation": opID, "error": err.Error()},
		})
	}
}

// settleOperation decides an operation whose outcome is unknown from the provider's own ledger and
// closes it. It answers whether the operation reached the bank; anything it cannot decide is
// ErrOperationUnresolved, and the operation stays open.
func settleOperation(ctx context.Context, ledger RefundLedgerReader, store PaymentStore, target OperationTarget, op *PaymentOperation, logID int64) (bool, error) {
	key := target.PaymentKey
	led, err := ledger.RefundLedger(ctx, key.ProviderPaymentID, logID)
	if err != nil {
		return false, operationUnresolved(key, op, "ledger read failed: "+err.Error())
	}

	landed, known := false, false
	switch op.Kind {
	case OperationCancel:
		landed, known = led.Reversed, true
	case OperationRefund:
		if op.Amount == nil || op.RefundedBefore == nil {
			break // without the amount and the total before it, the ledger cannot place the refund
		}
		switch led.RefundedMinor {
		case *op.RefundedBefore + MinorUnits(*op.Amount):
			landed, known = true, true
		case *op.RefundedBefore:
			known = true
		}
	}
	if !known {
		return false, operationUnresolved(key, op, "the provider's refunds do not place this one")
	}
	if !landed && !op.Aged {
		// A ledger read seconds after the call may not list it yet; only a landed one is certain now.
		return false, ErrOperationInFlight
	}

	outcome := OutcomeRefused
	if landed {
		outcome = OutcomeSucceeded
	}
	if err := store.CloseOperation(ctx, op.ID, outcome); err != nil {
		return false, operationUnresolved(key, op, "close failed: "+err.Error())
	}
	logger.Info("Unknown payment operation settled from the provider ledger", logger.LogContext{
		Provider: key.Provider,
		Fields:   map[string]any{"payment_id": key.ProviderPaymentID, "operation": op.ID, "outcome": string(outcome)},
	})
	return landed, nil
}

// operationOutcome reads how a provider call ended. Refused needs proof that no money moved: the call
// was not sent, never connected, or the provider answered with a definite no (declined). Any other
// failure is unknown: an error may have reached the bank, and an answer may mean "still processing".
func operationOutcome(success, declined bool, err error) OperationOutcome {
	var refusal *ProviderRefusal
	switch {
	case err == nil && success:
		return OutcomeSucceeded
	case err == nil && declined,
		errors.Is(err, ErrNotSent), errors.Is(err, ErrProviderUnreachable), errors.As(err, &refusal):
		return OutcomeRefused
	default:
		return OutcomeUnknown
	}
}

// finishOperation closes an operation. A failed close leaves it pending, which counts as unknown once aged.
func (r paymentRecorder) finishOperation(ctx context.Context, providerName string, opID int64, outcome OperationOutcome) {
	ctx, cancel := afterProvider(ctx)
	defer cancel()
	if err := r.store.CloseOperation(ctx, opID, outcome); err != nil {
		logger.Error("Failed to close payment operation", err, logger.LogContext{
			Provider: providerName,
			Fields:   map[string]any{"operation": opID, "outcome": string(outcome)},
		})
	}
}

// logOperationRefusal closes the request's log row for a cancel or refund the guard refused.
func (s *PaymentService) logOperationRefusal(ctx context.Context, logID int64, code string, refusal error, start time.Time) {
	if logID <= 0 || s.logger == nil {
		return
	}
	if err := s.logger.LogError(ctx, logID, code, refusal.Error(), time.Since(start).Milliseconds()); err != nil {
		logger.Warn("Failed to log a refused cancel or refund", logger.LogContext{Fields: map[string]any{"log_id": logID, "error": err.Error()}})
	}
}

// logReplay closes the request's log row with the answer given for an operation that had already
// reached the bank.
func (s *PaymentService) logReplay(ctx context.Context, logID int64, resp any, start time.Time) {
	if logID <= 0 || s.logger == nil {
		return
	}
	if err := s.logger.LogResponse(ctx, logID, resp, time.Since(start).Milliseconds()); err != nil {
		logger.Warn("Failed to log a replayed cancel or refund", logger.LogContext{Fields: map[string]any{"log_id": logID, "error": err.Error()}})
	}
}

func operationNotRecorded(key PaymentKey, step string, err error) error {
	logger.Error("Cancel or refund refused: "+step+" failed", err, logger.LogContext{
		Provider: key.Provider,
		Fields:   map[string]any{"payment_id": key.ProviderPaymentID},
	})
	return ErrOperationNotRecorded
}

func operationUnresolved(key PaymentKey, op *PaymentOperation, why string) error {
	logger.Warn("Cancel or refund refused: an earlier one is unresolved", logger.LogContext{
		Provider: key.Provider,
		Fields:   map[string]any{"payment_id": key.ProviderPaymentID, "operation": op.ID, "kind": op.Kind, "reason": why},
	})
	return ErrOperationUnresolved
}

func sameAmount(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return MinorUnits(*a) == MinorUnits(*b)
}
