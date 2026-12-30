package provider

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// Operation kinds recorded in payment_operations.
const (
	OperationCancel = "cancel"
	OperationRefund = "refund"
)

// OperationOutcome is how a cancel or refund ended. Unknown means the provider call failed after it
// may have reached the bank.
type OperationOutcome string

const (
	OutcomePending   OperationOutcome = "pending"
	OutcomeSucceeded OperationOutcome = "succeeded"
	OutcomeRefused   OperationOutcome = "refused"
	OutcomeUnknown   OperationOutcome = "unknown"
)

// operationSettleAfter is how old an open operation must be before the provider's ledger may call it
// not landed: the handler gives up after 30 s and the slowest provider client after 60 s, so by then a call
// has ended, and a pending one lost its close.
const operationSettleAfter = 2 * time.Minute

var (
	// ErrOperationInFlight refuses a cancel or refund while another one for the payment is running.
	ErrOperationInFlight = errors.New("another cancel or refund for this payment is in progress; retry later")
	// ErrOperationUnresolved refuses a cancel or refund while an earlier one has no known outcome: it
	// may have reached the bank, so sending another could return the money twice.
	ErrOperationUnresolved = errors.New("an earlier cancel or refund for this payment has no known outcome yet; retry later")
	// ErrOperationNotRecorded refuses a cancel or refund that could not be recorded first.
	ErrOperationNotRecorded = errors.New("cancel or refund could not be recorded")
	// ErrNotSent marks a cancel or refund that failed before anything that moves money was sent, so it
	// closes as refused. A provider error without it may have reached the bank.
	ErrNotSent = errors.New("the operation was not sent to the provider")
)

// notSentError keeps the message of the error it marks.
type notSentError struct{ err error }

func (e notSentError) Error() string        { return e.err.Error() }
func (e notSentError) Unwrap() error        { return e.err }
func (e notSentError) Is(target error) bool { return target == ErrNotSent }

// NotSent marks err as ErrNotSent. Providers use it for what they refuse themselves and for a failed
// lookup made before the cancel or refund call, never for the call itself.
func NotSent(err error) error { return notSentError{err: err} }

// OperationTarget is what a cancel or refund is on. PaymentRowID is 0 when there is no payments row.
type OperationTarget struct {
	PaymentKey
	PaymentRowID int64
}

// PaymentOperation is a payment's open cancel or refund.
type PaymentOperation struct {
	ID     int64
	Kind   string
	Amount *float64 // nil for a cancel or a full refund
	// RefundedBefore is the bank's refund total read just before this refund was sent, in minor units;
	// nil when it could not be read.
	RefundedBefore *int64
	Outcome        OperationOutcome
	// Aged is an operation last written longer than operationSettleAfter ago.
	Aged bool
}

// operationOfTarget matches a target's operations ($1 row, $2 tenant, $3 provider, $4 environment, $5
// reference). The row alone matches those a release before the reference columns wrote.
const operationOfTarget = `(payment_id = $1 OR (tenant_id = $2 AND environment = $4 AND reference = $5
			AND provider_id = (SELECT id FROM providers WHERE name = $3 AND active ORDER BY id LIMIT 1)))`

func (t OperationTarget) args() []any {
	return []any{nullInt64(t.PaymentRowID), t.TenantID, t.Provider, t.Environment, t.ProviderPaymentID}
}

// OpenOperation records a cancel or refund before the provider is called. While another operation
// on the target is open, a partial unique index refuses it with ErrOperationInFlight.
func (s *SQLPaymentStore) OpenOperation(ctx context.Context, target OperationTarget, kind string, amount *float64, logID int64) (int64, error) {
	var id int64
	// The amount is stored as the minor units sent to the provider, so the ledger comparison matches.
	var stored any
	if amount != nil {
		stored = float64(MinorUnits(*amount)) / 100
	}
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO payment_operations (payment_id, tenant_id, provider_id, environment, reference, kind, amount, outcome, log_id)
		VALUES ($1, $2, (SELECT id FROM providers WHERE name = $3 AND active ORDER BY id LIMIT 1), $4, $5, $6, $7::numeric, $8, $9::bigint)
		RETURNING id`,
		append(target.args(), kind, stored, string(OutcomePending), nullInt64(logID))...,
	).Scan(&id)
	var dbErr *pq.Error
	if errors.As(err, &dbErr) && dbErr.Code == "23505" {
		return 0, ErrOperationInFlight
	}
	if err != nil {
		return 0, fmt.Errorf("failed to open payment operation: %w", err)
	}
	return id, nil
}

// RecordRefundedBefore stores the bank's refund total a pending refund starts from.
func (s *SQLPaymentStore) RecordRefundedBefore(ctx context.Context, opID, refundedMinor int64) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE payment_operations SET refunded_before_minor = $2, updated_at = now()
		WHERE id = $1 AND outcome = 'pending'`, opID, refundedMinor)
	if err != nil {
		return fmt.Errorf("failed to record the refund total before a refund: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("payment operation %d was not pending (%v)", opID, err)
	}
	return nil
}

// CloseOperation sets the outcome of an open operation.
func (s *SQLPaymentStore) CloseOperation(ctx context.Context, opID int64, outcome OperationOutcome) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE payment_operations SET outcome = $2, updated_at = now()
		WHERE id = $1 AND outcome IN ('pending', 'unknown')`, opID, string(outcome))
	if err != nil {
		return fmt.Errorf("failed to close payment operation: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("payment operation %d was not open (%v)", opID, err)
	}
	return nil
}

// UnsettledOperation returns the target's open operation, or nil when there is none.
func (s *SQLPaymentStore) UnsettledOperation(ctx context.Context, target OperationTarget) (*PaymentOperation, error) {
	var op PaymentOperation
	var amount sql.NullFloat64
	var before sql.NullInt64
	var outcome string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, kind, amount, refunded_before_minor, outcome, updated_at < now() - make_interval(secs => $6)
		FROM payment_operations
		WHERE `+operationOfTarget+` AND outcome IN ('pending', 'unknown')
		ORDER BY id LIMIT 1`,
		append(target.args(), operationSettleAfter.Seconds())...,
	).Scan(&op.ID, &op.Kind, &amount, &before, &outcome, &op.Aged)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read open payment operation: %w", err)
	}
	op.Outcome = OperationOutcome(outcome)
	if amount.Valid {
		op.Amount = &amount.Float64
	}
	if before.Valid {
		op.RefundedBefore = &before.Int64
	}
	return &op, nil
}

// RefundTotal is what GoPay recorded as refunded. Whole is a refund sent without an amount, which
// returns everything; Amount does not count it.
type RefundTotal struct {
	Amount float64
	Whole  bool
}

// SucceededRefundTotal is what GoPay recorded as refunded on the target.
func (s *SQLPaymentStore) SucceededRefundTotal(ctx context.Context, target OperationTarget) (RefundTotal, error) {
	var total RefundTotal
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(sum(amount), 0)::float8, COALESCE(bool_or(amount IS NULL), false) FROM payment_operations
		WHERE `+operationOfTarget+` AND kind = 'refund' AND outcome = 'succeeded'`, target.args()...,
	).Scan(&total.Amount, &total.Whole)
	if err != nil {
		return RefundTotal{}, fmt.Errorf("failed to sum refunds: %w", err)
	}
	return total, nil
}
