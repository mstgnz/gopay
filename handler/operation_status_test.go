package handler

import (
	"context"
	"encoding/json"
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
		err          error
		status       int
		code, result string
	}{
		{provider.ErrPaymentStartInFlight, http.StatusConflict, provider.CodePaymentInProgress, ""},
		{provider.ErrProviderUnreachable, http.StatusInternalServerError, provider.CodeProviderUnreachable, "PROVIDER_UNREACHABLE"},
		{errors.New("timeout"), http.StatusInternalServerError, startErrorGeneric, ""},
	} {
		err := fmt.Errorf("start: %w", tc.err)
		for name, write := range map[string]func(http.ResponseWriter, error){
			"card": writePaymentStartError, "saved card": (&CardHandler{}).writePayError,
		} {
			rr := httptest.NewRecorder()
			write(rr, err)
			var body map[string]any
			if jsonErr := json.Unmarshal(rr.Body.Bytes(), &body); jsonErr != nil {
				t.Fatal(jsonErr)
			}
			result, _ := body["resultCode"].(string)
			_, sent := body["resultCode"]
			if rr.Code != tc.status || body["errorCode"] != tc.code || result != tc.result || sent != (tc.result != "") {
				t.Errorf("%s, %v: %d %s", name, tc.err, rr.Code, rr.Body)
			}
		}
	}
	for err, want := range map[error]int{provider.ErrSavedCardNotFound: http.StatusNotFound, provider.ErrCardStorageUnsupported: http.StatusBadRequest} {
		rr := httptest.NewRecorder()
		if (&CardHandler{}).writePayError(rr, err); rr.Code != want {
			t.Errorf("saved card, %v: %d, want %d", err, rr.Code, want)
		}
	}
}

// The payer's return carries the result code, and carries none for a paid payment.
func TestCallbackFormResultCode(t *testing.T) {
	for name, tc := range map[string]struct {
		resp *provider.PaymentResponse
		err  error
		want string
	}{
		"paid":     {resp: &provider.PaymentResponse{Success: true, Status: provider.StatusSuccessful}},
		"declined": {resp: &provider.PaymentResponse{Status: provider.StatusFailed, ResultCode: provider.ResultDeclined}, want: "DECLINED"},
		"error":    {resp: &provider.PaymentResponse{}, err: errors.New("bank answer not readable"), want: "UNKNOWN"},
	} {
		tc.resp.RedirectURL = "https://consumer.example/return"
		mock := &MockPaymentService{Complete3DPaymentFunc: func(context.Context, string, string, map[string]string) (*provider.PaymentResponse, error) {
			return tc.resp, tc.err
		}}
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("provider", "paycell")
		req := httptest.NewRequest(http.MethodPost, "/v1/callback/paycell?state=1", nil)
		rr := httptest.NewRecorder()
		NewPaymentHandler(mock, validator.New()).HandleCallback(rr, req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx)))
		field := `name="resultCode"`
		if tc.want != "" {
			field += ` value="` + tc.want + `"`
		}
		if strings.Contains(rr.Body.String(), field) != (tc.want != "") {
			t.Errorf("%s: want result code %q in %s", name, tc.want, rr.Body)
		}
	}
}
