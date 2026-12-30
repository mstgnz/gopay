package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-playground/validator/v10"
	"github.com/mstgnz/gopay/provider"
)

// The status tells the consumer what may have happened to the money: 409 an earlier operation is open,
// 503 this one was never sent, 500 not known.
func TestRefundAndCancelErrorStatuses(t *testing.T) {
	for guardErr, want := range map[error]int{
		provider.ErrOperationInFlight:                                                  http.StatusConflict,
		provider.ErrOperationUnresolved:                                                http.StatusConflict,
		provider.ErrOperationNotRecorded:                                               http.StatusServiceUnavailable,
		provider.NotSent(errors.New("nkolay: sale not found")):                         http.StatusServiceUnavailable,
		fmt.Errorf("refund: %w: %w", provider.ErrProviderUnreachable, errors.New("x")): http.StatusServiceUnavailable,
		provider.NotSent(provider.ErrInvalidRequest):                                   http.StatusBadRequest,
		provider.ErrProviderUnavailable:                                                http.StatusInternalServerError,
		errors.New("paycell: timeout"):                                                 http.StatusInternalServerError,
	} {
		mock := &MockPaymentService{
			RefundPaymentFunc: func(context.Context, string, string, provider.RefundRequest) (*provider.RefundResponse, error) {
				return nil, guardErr
			},
			CancelPaymentFunc: func(context.Context, string, string, provider.CancelRequest) (*provider.PaymentResponse, error) {
				return nil, guardErr
			},
		}
		h := NewPaymentHandler(mock, validator.New())

		refund := httptest.NewRequest(http.MethodPost, "/v1/payments/paycell/refund?environment=sandbox",
			strings.NewReader(`{"paymentId":"P1","refundAmount":10}`))
		cancel := httptest.NewRequest(http.MethodDelete, "/v1/payments/paycell/P1?environment=sandbox", nil)
		for name, req := range map[string]*http.Request{"refund": refund, "cancel": cancel} {
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("provider", "paycell")
			rctx.URLParams.Add("paymentID", "P1")
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
			rr := httptest.NewRecorder()
			if name == "refund" {
				h.RefundPayment(rr, req)
			} else {
				h.CancelPayment(rr, req)
			}
			if rr.Code != want {
				t.Errorf("%s with %v: status %d, want %d", name, guardErr, rr.Code, want)
			}
		}
	}
}

// The same rule on the hosted routes. A checkout start keeps its own contract: 502 is retried there.
func TestHostedOperationErrorStatuses(t *testing.T) {
	unreachable := fmt.Errorf("%w: %w", provider.ErrProviderUnreachable, provider.ErrProviderUnavailable)
	for _, tc := range []struct {
		err       error
		operation int
		start     int
	}{
		{err: provider.ErrOperationInFlight, operation: http.StatusConflict, start: http.StatusConflict},
		{err: provider.ErrOperationUnresolved, operation: http.StatusConflict, start: http.StatusConflict},
		{err: provider.ErrOperationNotRecorded, operation: http.StatusServiceUnavailable, start: http.StatusServiceUnavailable},
		{err: unreachable, operation: http.StatusServiceUnavailable, start: http.StatusBadGateway},
		{err: provider.NotSent(context.DeadlineExceeded), operation: http.StatusServiceUnavailable, start: http.StatusBadGateway},
		{err: provider.ErrProviderUnavailable, operation: http.StatusBadGateway, start: http.StatusBadGateway},
	} {
		h := checkoutRouter(&fakeCheckoutService{err: tc.err}, &fakeMarketplaceService{})
		for path, req := range map[string]struct {
			body string
			want int
		}{
			"checkout":        {startBody, tc.start},
			"checkout/cancel": {`{"paymentId":"123","ip":"85.34.78.112"}`, tc.operation},
			"checkout/refund": {`{"paymentTransactionId":"7","price":"10.00","ip":"85.34.78.112"}`, tc.operation},
		} {
			if code, out := call(t, h, http.MethodPost, "/payments/iyzico/"+path+"?environment=sandbox", req.body); code != req.want || out.Success {
				t.Errorf("%s with %v: status %d, want %d", path, tc.err, code, req.want)
			}
		}
	}
}

// A second start of the same payment sent nothing and may follow one that charged.
func TestPaymentStartErrorStatuses(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{provider.ErrPaymentStartInFlight, http.StatusConflict, provider.CodePaymentInProgress},
		{provider.ErrProviderUnreachable, http.StatusInternalServerError, provider.CodeProviderUnreachable},
		{errors.New("timeout"), http.StatusInternalServerError, startErrorGeneric},
	} {
		err := fmt.Errorf("start: %w", tc.err)
		if status, code := paymentStartErrorStatus(err), paymentStartErrorCode(err); status != tc.status || code != tc.code {
			t.Errorf("%v: %d %s, want %d %s", tc.err, status, code, tc.status, tc.code)
		}
	}
	rr := httptest.NewRecorder()
	(&CardHandler{}).writeServiceError(rr, "Payment failed", fmt.Errorf("start: %w", provider.ErrPaymentStartInFlight))
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), provider.CodePaymentInProgress) {
		t.Errorf("saved card: %d %s", rr.Code, rr.Body)
	}
}
