package provider

import (
	"cmp"
	"context"

	"github.com/mstgnz/gopay/infra/logger"
)

// ResultCode says why an answer is not a success, in the same words for every provider. ErrorCode
// keeps the bank's own code.
type ResultCode string

const (
	ResultProcessing          ResultCode = "PROCESSING"           // the bank is still working on it
	ResultUnknown             ResultCode = "UNKNOWN"              // money may have moved; ask for the status
	ResultUseRefund           ResultCode = "USE_REFUND"           // too late to cancel
	ResultUseCancel           ResultCode = "USE_CANCEL"           // too early to refund
	ResultInsufficientFunds   ResultCode = "INSUFFICIENT_FUNDS"   // the card has no limit left
	ResultSessionExpired      ResultCode = "SESSION_EXPIRED"      // the payer never finished the 3D page
	ResultDeclined            ResultCode = "DECLINED"             // any other definite no
	ResultProviderUnreachable ResultCode = "PROVIDER_UNREACHABLE" // nothing was sent
)

// The apply functions give every provider's answer the same status words, money fields and result
// code. They change the answer in place, before it is recorded, logged and sent. An adapter only sets
// what the bank alone can know; a money value it did set is never replaced.

// applyStartContract is for a payment start. A 3D start, or any answer with a page for the payer, is
// not paid yet; the return or a status query decides. A refused 3D start stays failed: without a page
// nothing can be charged.
func applyStartContract(resp *PaymentResponse, use3D bool, amount float64, currency string) {
	if resp.Success && resp.Status == StatusSuccessful && (use3D || resp.HTML != "") {
		resp.Status = StatusPending
	}
	if !use3D {
		resp.keepUncertainOpen()
	}
	resp.fillSale(amount, currency)
	resp.setResultCode()
}

// applyCallbackContract is for the payer's return from the 3D page.
func applyCallbackContract(resp *PaymentResponse, state *CallbackState) {
	resp.keepUncertainOpen()
	resp.fillSale(state.Amount, state.Currency)
	resp.setResultCode()
}

// applyCancelContract is for an answered cancel: cancelled or failed, whatever the provider calls it.
func applyCancelContract(resp *PaymentResponse, paymentID string, row PaymentRow) {
	resp.Status = StatusFailed
	if resp.Success {
		resp.Status = StatusCancelled
	}
	resp.PaymentID = cmp.Or(resp.PaymentID, paymentID)
	resp.fillSale(row.Amount, row.Currency)
	resp.setResultCode()
}

// applyRefundContract is for an answered refund: refunded or failed. The amount is of this refund.
func applyRefundContract(resp *RefundResponse, request RefundRequest) {
	resp.PaymentID = cmp.Or(resp.PaymentID, request.PaymentID)
	resp.RefundAmount = cmp.Or(resp.RefundAmount, request.RefundAmount)
	if resp.Success {
		resp.Status, resp.ResultCode = string(StatusRefunded), ""
		return
	}
	resp.Status, resp.ResultCode = string(StatusFailed), cmp.Or(resp.ResultCode, ResultDeclined)
}

// applyStatusContract is for a status answer. p is the provider that gave it.
func (r paymentRecorder) applyStatusContract(ctx context.Context, p any, key PaymentKey, row PaymentRow, resp *PaymentResponse) {
	resp.keepUncertainOpen()
	resp.PaymentID = cmp.Or(resp.PaymentID, key.ProviderPaymentID)
	resp.fillSale(row.Amount, row.Currency)
	r.applyRefunds(ctx, p, key, row, resp)
	resp.Success = resp.Status == StatusSuccessful
	resp.setResultCode()
}

// applyRefunds decides between successful and refunded: refunded only when the whole sale was given
// back. Without a refund on record, or without the sale amount, the provider's own word stands.
func (r paymentRecorder) applyRefunds(ctx context.Context, p any, key PaymentKey, row PaymentRow, resp *PaymentResponse) {
	if resp.Status != StatusSuccessful && resp.Status != StatusRefunded {
		return
	}
	total := RefundTotal{Amount: resp.RefundedAmount}
	if _, reads := p.(RefundLedgerReader); !reads {
		var ok bool
		if total, ok = r.recordedRefunds(ctx, key, row); !ok {
			return
		}
	}
	if total.Whole {
		total.Amount = resp.Amount
	}
	resp.RefundedAmount = total.Amount
	switch {
	case total.returned(resp.Amount):
		resp.Status = StatusRefunded
	case MinorUnits(total.Amount) > 0 && resp.Amount > 0:
		resp.Status = StatusSuccessful
	}
}

// recordedRefunds is what GoPay's own refunds returned; false when it cannot be read (logged).
func (r paymentRecorder) recordedRefunds(ctx context.Context, key PaymentKey, row PaymentRow) (RefundTotal, bool) {
	if r.store == nil {
		return RefundTotal{}, false
	}
	ctx, cancel := afterProvider(ctx)
	defer cancel()
	total, err := r.store.SucceededRefundTotal(ctx, OperationTarget{PaymentKey: key, PaymentRowID: row.ID})
	if err != nil {
		logger.Error("Failed to read the refund total", err, logger.LogContext{
			Provider: key.Provider,
			Fields:   map[string]any{"payment_id": key.ProviderPaymentID},
		})
		return RefundTotal{}, false
	}
	return total, true
}

// refundEvent is the event of an answered refund, read after its operation closed. The payment turns
// to refunded only when nothing of the sale is left; until then it stays paid.
func (r paymentRecorder) refundEvent(ctx context.Context, key PaymentKey, row PaymentRow, ev PaymentEvent) PaymentEvent {
	if ev.PaymentStatus != StatusRefunded || ev.Amount == nil {
		return ev
	}
	if total, ok := r.recordedRefunds(ctx, key, row); !ok || !total.returned(row.Amount) {
		ev.PaymentStatus = ""
	}
	return ev
}

// returned reports whether the whole sale was given back. An unknown sale amount is never whole.
func (t RefundTotal) returned(sale float64) bool {
	return t.Whole || (sale > 0 && MinorUnits(t.Amount) >= MinorUnits(sale))
}

// keepUncertainOpen turns a failed sale into a pending one when the provider is not sure about it.
// Consumers read failed as final and may charge the payer again.
func (resp *PaymentResponse) keepUncertainOpen() {
	if resp.Status == StatusFailed && (resp.ResultCode == ResultUnknown || resp.ResultCode == ResultProcessing) {
		resp.Status = StatusPending
	}
}

func (resp *PaymentResponse) fillSale(amount float64, currency string) {
	resp.Amount = cmp.Or(resp.Amount, amount)
	resp.Currency = cmp.Or(resp.Currency, currency)
}

// setResultCode keeps the adapter's code on an answer that is not a success and names the rest. A
// cancelled or refunded payment is an answer, not a failure.
func (resp *PaymentResponse) setResultCode() {
	fallback := ResultUnknown
	switch resp.Status {
	case StatusPending, StatusProcessing:
		fallback = ResultProcessing
	case StatusFailed:
		fallback = ResultDeclined
	case StatusCancelled, StatusRefunded:
		resp.ResultCode = ""
		return
	}
	if resp.Success {
		resp.ResultCode = ""
		return
	}
	resp.ResultCode = cmp.Or(resp.ResultCode, fallback)
}
