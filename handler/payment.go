package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-playground/validator/v10"
	"github.com/mstgnz/gopay/infra/logger"
	"github.com/mstgnz/gopay/infra/middle"
	"github.com/mstgnz/gopay/infra/response"
	"github.com/mstgnz/gopay/provider"
)

// PaymentServiceInterface defines the interface for payment operations
type PaymentServiceInterface interface {
	CreatePayment(ctx context.Context, environment, providerName string, request provider.PaymentRequest) (*provider.PaymentResponse, error)
	GetPaymentStatus(ctx context.Context, environment, providerName string, request provider.GetPaymentStatusRequest) (*provider.PaymentResponse, error)
	CancelPayment(ctx context.Context, environment, providerName string, request provider.CancelRequest) (*provider.PaymentResponse, error)
	RefundPayment(ctx context.Context, environment, providerName string, request provider.RefundRequest) (*provider.RefundResponse, error)
	GetInstallmentCount(ctx context.Context, environment, providerName string, request provider.InstallmentInquireRequest) (provider.InstallmentInquireResponse, error)
	GetCommission(ctx context.Context, environment, providerName string, request provider.CommissionRequest) (provider.CommissionResponse, error)
	Complete3DPayment(ctx context.Context, providerName, state string, data map[string]string) (*provider.PaymentResponse, error)
	ValidateWebhook(ctx context.Context, environment, providerName string, data map[string]string, headers map[string]string) (bool, map[string]string, error)
}

// PaymentHandler handles payment related HTTP requests
type PaymentHandler struct {
	paymentService PaymentServiceInterface
	validate       *validator.Validate
}

// NewPaymentHandler creates a new payment handler
func NewPaymentHandler(paymentService PaymentServiceInterface, validate *validator.Validate) *PaymentHandler {
	return &PaymentHandler{
		paymentService: paymentService,
		validate:       validate,
	}
}

// ProcessPayment handles payment requests
func (h *PaymentHandler) ProcessPayment(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Parse the payment request
	var req provider.PaymentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request format", err)
		return
	}
	req.ClientIP = middle.GetClientIP(r)
	req.ClientUserAgent = r.Header.Get("User-Agent")

	// Validate the request
	if err := h.validate.Struct(req); err != nil {
		response.Error(w, http.StatusBadRequest, "Validation error", err)
		return
	}

	// Get provider name from URL path parameter (or empty for default)
	providerName := chi.URLParam(r, "provider")

	environment, err := environmentFromRequest(r)
	if err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid environment", err)
		return
	}

	// Process the payment
	resp, err := h.paymentService.CreatePayment(ctx, environment, providerName, req)
	if err != nil {
		writePaymentStartError(w, err)
		return
	}

	// Return response
	response.Return(w, http.StatusOK, resp.Success, "Payment processed", resp)
}

// startErrorGeneric is the errorCode of every other failed start. It says nothing about the
// outcome: a non-3D start can be charged while its call reports an error.
const startErrorGeneric = "PAYMENT_ERROR"

// writePaymentStartError answers a payment start that returned an error, with a card or a saved card.
func writePaymentStartError(w http.ResponseWriter, err error) {
	code, resultCode := paymentStartErrorCode(err), ""
	if code == provider.CodeProviderUnreachable {
		resultCode = string(provider.ResultProviderUnreachable)
	}
	response.ErrorWithCodes(w, paymentStartErrorStatus(err), "Payment failed", code, resultCode, err)
}

// paymentStartErrorCode is the errorCode of a failed payment start. PROVIDER_UNREACHABLE means the
// failing call never connected; a start makes its charging call last, so no charge was sent.
func paymentStartErrorCode(err error) string {
	if errors.Is(err, provider.ErrPaymentStartInFlight) {
		return provider.CodePaymentInProgress
	}
	if errors.Is(err, provider.ErrProviderUnreachable) {
		return provider.CodeProviderUnreachable
	}
	return startErrorGeneric
}

// paymentStartErrorStatus is 409 for a start refused because the same payment is being started, which
// sent nothing to the provider, and 500 for every other failure.
func paymentStartErrorStatus(err error) int {
	if errors.Is(err, provider.ErrPaymentStartInFlight) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

// GetPaymentStatus handles payment status requests
func (h *PaymentHandler) GetPaymentStatus(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get provider and payment ID from URL path parameters
	providerName := chi.URLParam(r, "provider")
	paymentID := chi.URLParam(r, "paymentID")

	if paymentID == "" {
		response.Error(w, http.StatusBadRequest, "Missing payment ID", nil)
		return
	}

	environment, err := environmentFromRequest(r)
	if err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid environment", err)
		return
	}

	// Get payment status
	resp, err := h.paymentService.GetPaymentStatus(ctx, environment, providerName, provider.GetPaymentStatusRequest{
		PaymentID: paymentID,
	})
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "Failed to get payment status", err)
		return
	}

	// Return response
	response.Return(w, http.StatusOK, resp.Success, resp.Message, resp)
}

// CancelPayment handles payment cancellation requests
func (h *PaymentHandler) CancelPayment(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get provider and payment ID from URL path parameters
	providerName := chi.URLParam(r, "provider")
	paymentID := chi.URLParam(r, "paymentID")

	if paymentID == "" {
		response.Error(w, http.StatusBadRequest, "Missing payment ID", nil)
		return
	}

	environment, err := environmentFromRequest(r)
	if err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid environment", err)
		return
	}

	// Parse reason from request body
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// Continue with empty reason if parsing fails
		req.Reason = ""
	}

	// Cancel payment
	resp, err := h.paymentService.CancelPayment(ctx, environment, providerName, provider.CancelRequest{
		PaymentID: paymentID,
		Reason:    req.Reason,
	})
	if err != nil {
		response.Error(w, operationErrorStatus(err), "Failed to cancel payment", err)
		return
	}

	// Return response
	response.Return(w, http.StatusOK, resp.Success, resp.Message, resp)
}

// operationErrorStatus is the HTTP status of a failed cancel or refund: 409 an earlier one is open, 503
// this one was not sent, 500 its outcome is unknown.
func operationErrorStatus(err error) int {
	switch {
	case errors.Is(err, provider.ErrOperationInFlight), errors.Is(err, provider.ErrOperationUnresolved):
		return http.StatusConflict
	case errors.Is(err, provider.ErrInvalidRequest):
		return http.StatusBadRequest
	case errors.Is(err, provider.ErrOperationNotRecorded), operationNotSent(err):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// operationNotSent reports a cancel or refund that failed before it reached the provider, the errors
// on which the duplicate guard frees the payment.
func operationNotSent(err error) bool {
	return errors.Is(err, provider.ErrNotSent) || errors.Is(err, provider.ErrProviderUnreachable)
}

// RefundPayment handles payment refund requests
func (h *PaymentHandler) RefundPayment(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get provider from URL path parameter
	providerName := chi.URLParam(r, "provider")

	environment, err := environmentFromRequest(r)
	if err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid environment", err)
		return
	}

	// Parse refund request
	var req provider.RefundRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request format", err)
		return
	}

	// Validate the request
	if err := h.validate.Struct(req); err != nil {
		response.Error(w, http.StatusBadRequest, "Validation error", err)
		return
	}

	// Process refund
	resp, err := h.paymentService.RefundPayment(ctx, environment, providerName, req)
	if err != nil {
		response.Error(w, operationErrorStatus(err), "Failed to refund payment", err)
		return
	}

	// Return response
	response.Return(w, http.StatusOK, resp.Success, resp.Message, resp)
}

func (h *PaymentHandler) GetInstallments(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get provider from URL path parameter
	providerName := chi.URLParam(r, "provider")
	if providerName == "" {
		response.Error(w, http.StatusBadRequest, "Provider parameter is required", nil)
		return
	}

	environment, err := environmentFromRequest(r)
	if err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid environment", err)
		return
	}

	// Parse request body
	var req provider.InstallmentInquireRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request format", err)
		return
	}

	if req.Amount == 0 {
		response.Error(w, http.StatusBadRequest, "Amount is required", nil)
		return
	}

	// Get installment count
	resp, err := h.paymentService.GetInstallmentCount(ctx, environment, providerName, req)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "Failed to get installment count", err)
		return
	}

	// Return response
	response.Success(w, http.StatusOK, "Installment count retrieved", resp)
}

func (h *PaymentHandler) GetCommission(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get provider from URL path parameter
	providerName := chi.URLParam(r, "provider")
	if providerName == "" {
		response.Error(w, http.StatusBadRequest, "Provider parameter is required", nil)
		return
	}

	environment, err := environmentFromRequest(r)
	if err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid environment", err)
		return
	}

	// Parse request body
	var req provider.CommissionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request format", err)
		return
	}

	resp, err := h.paymentService.GetCommission(ctx, environment, providerName, req)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "Failed to get commission", err)
		return
	}

	response.Return(w, http.StatusOK, resp.Success, resp.Message, resp)
}

// callbackFailedText is what the payer sees when a 3D callback fails; the cause is logged.
const callbackFailedText = "Payment callback could not be completed"

// Enhanced callback URL parsing and redirect logic
func (h *PaymentHandler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get provider from URL path parameter
	providerName := chi.URLParam(r, "provider")
	if providerName == "" {
		response.Error(w, http.StatusBadRequest, "Provider parameter is required", nil)
		return
	}

	state := r.URL.Query().Get("state")
	if state == "" {
		response.Error(w, http.StatusBadRequest, "Missing state", nil)
		return
	}

	// Parse form data (required for POST form submissions from payment gateways)
	if err := r.ParseForm(); err != nil {
		response.Error(w, http.StatusBadRequest, "Failed to parse form data: "+err.Error(), nil)
		return
	}

	// Combine form and query parameters
	callbackData := make(map[string]string)
	// form data
	for key, values := range r.Form {
		if len(values) > 0 {
			callbackData[key] = values[0]
		}
	}
	// query parameters
	for key, values := range r.URL.Query() {
		if len(values) > 0 {
			callbackData[key] = values[0]
		}
	}
	// json body
	if r.Header.Get("Content-Type") == "application/json" {
		var jsonData map[string]any
		if err := json.NewDecoder(r.Body).Decode(&jsonData); err == nil {
			for k, v := range jsonData {
				if str, ok := v.(string); ok {
					callbackData[k] = str
				} else {
					callbackData[k] = fmt.Sprintf("%v", v)
				}
			}
		}
	}

	// Complete 3D payment
	paymentResp, err := h.paymentService.Complete3DPayment(ctx, providerName, state, callbackData)

	if err != nil {
		// The payer's browser renders both answers, so the error text stays in the log.
		logger.Warn("3D callback failed", logger.LogContext{
			Provider: providerName,
			Fields:   map[string]any{"error": err.Error()},
		})
		if paymentResp != nil && paymentResp.RedirectURL != "" {
			h.postRedirect(w, paymentResp.RedirectURL, map[string]string{
				"success":    "false",
				"status":     "failed",
				"errorCode":  "500",
				"resultCode": string(provider.ResultUnknown), // the payment may have been taken
				"message":    callbackFailedText,
				"sessionId":  paymentResp.SessionID,
			})
		} else {
			response.Error(w, http.StatusInternalServerError, callbackFailedText, nil)
		}
		return
	}

	// Check if response is valid before using it
	if paymentResp == nil || paymentResp.RedirectURL == "" {
		response.Error(w, http.StatusInternalServerError, "Invalid payment response", nil)
		return
	}

	form := map[string]string{
		"success":       strconv.FormatBool(paymentResp.Success),
		"paymentId":     paymentResp.PaymentID,
		"status":        string(paymentResp.Status),
		"message":       paymentResp.Message,
		"errorCode":     paymentResp.ErrorCode,
		"transactionId": paymentResp.TransactionID,
		"amount":        fmt.Sprintf("%.2f", paymentResp.Amount),
		"currency":      paymentResp.Currency,
		"sessionId":     paymentResp.SessionID,
	}
	if paymentResp.ResultCode != "" {
		form["resultCode"] = string(paymentResp.ResultCode)
	}
	h.postRedirect(w, paymentResp.RedirectURL, form)
}

var urlSchemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*:`)

// hasUnsafeScheme reports whether a browser would read the URL as a scheme other than http or
// https. It normalizes as the URL standard does first (tab and newline removed anywhere, C0
// controls and spaces trimmed), so "java\tscript:" is caught. A URL without a scheme passes, as
// it always has.
func hasUnsafeScheme(raw string) bool {
	cleaned := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, raw)
	cleaned = strings.TrimFunc(cleaned, func(r rune) bool { return r <= ' ' })

	scheme := urlSchemeRe.FindString(cleaned)
	if scheme == "" {
		return false
	}
	scheme = strings.ToLower(strings.TrimSuffix(scheme, ":"))
	return scheme != "http" && scheme != "https"
}

// postRedirect creates an HTML form and auto-submits it to perform POST redirect
func (h *PaymentHandler) postRedirect(w http.ResponseWriter, url string, data map[string]string) {
	// Safety check for empty URL
	if url == "" {
		response.Error(w, http.StatusInternalServerError, "Redirect URL is empty", nil)
		return
	}
	// The URL is the tenant's callbackUrl. A javascript: target would run script on this origin,
	// where the dashboard keeps its admin token.
	if hasUnsafeScheme(url) {
		logger.Warn("Callback redirect refused: URL scheme is not http or https", logger.LogContext{
			Fields: map[string]any{"redirect_url": url},
		})
		response.Error(w, http.StatusInternalServerError, "Redirect URL is not allowed", nil)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	// Every interpolated value is HTML-escaped: messages come from providers and error text.
	// The browser unescapes attribute values before submitting, so the consumer receives the
	// same strings as before.
	var page strings.Builder
	fmt.Fprintf(&page, `<!DOCTYPE html>
<html>
<head>
    <title>Processing...</title>
</head>
<body>
    <form id="redirectForm" method="POST" action="%s">`, html.EscapeString(url))

	for key, value := range data {
		fmt.Fprintf(&page, `
        <input type="hidden" name="%s" value="%s">`, html.EscapeString(key), html.EscapeString(value))
	}

	page.WriteString(`
    </form>
    <script>
        document.getElementById('redirectForm').submit();
    </script>
</body>
</html>`)

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(page.String()))
}

// Enhanced HandleWebhook with async processing and retry logic
func (h *PaymentHandler) HandleWebhook(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get provider from URL path parameter
	providerName := chi.URLParam(r, "provider")
	if providerName == "" {
		response.Error(w, http.StatusBadRequest, "Provider parameter is required", nil)
		return
	}

	environment, err := environmentFromRequest(r)
	if err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid environment", err)
		return
	}

	// Parse webhook data based on content type
	var webhookData map[string]string
	contentType := r.Header.Get("Content-Type")

	if strings.Contains(contentType, "application/x-www-form-urlencoded") {
		// Parse form data
		if err := r.ParseForm(); err != nil {
			response.Error(w, http.StatusBadRequest, "Invalid form data", err)
			return
		}

		webhookData = make(map[string]string)
		for key, values := range r.Form {
			if len(values) > 0 {
				webhookData[key] = values[0]
			}
		}
	} else {
		// Parse JSON data
		if err := json.NewDecoder(r.Body).Decode(&webhookData); err != nil {
			response.Error(w, http.StatusBadRequest, "Invalid JSON webhook data", err)
			return
		}
	}

	// Extract headers for validation
	headers := make(map[string]string)
	for key, values := range r.Header {
		if len(values) > 0 {
			headers[key] = values[0]
		}
	}

	// Validate webhook signature
	isValid, paymentData, err := h.paymentService.ValidateWebhook(ctx, environment, providerName, webhookData, headers)
	if err != nil {
		// Log validation error but respond with 200 to prevent retries for invalid webhooks
		h.logWebhookError(providerName, "validation_failed", err, webhookData)
		response.Error(w, http.StatusBadRequest, "Webhook validation failed", err)
		return
	}

	if !isValid {
		h.logWebhookError(providerName, "invalid_signature", errors.New("invalid webhook signature"), webhookData)
		response.Error(w, http.StatusBadRequest, "Invalid webhook signature", nil)
		return
	}

	// Process webhook asynchronously to respond quickly
	go h.processWebhookAsync(ctx, environment, providerName, paymentData, webhookData)

	// Respond immediately with success
	response.Success(w, http.StatusOK, "Webhook received and processing", map[string]string{
		"status":    "accepted",
		"paymentId": paymentData["paymentId"],
	})
}

// Async webhook processing for better performance
func (h *PaymentHandler) processWebhookAsync(ctx context.Context, environment, providerName string, paymentData, rawWebhookData map[string]string) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	paymentID := paymentData["paymentId"]
	if paymentID == "" {
		h.logWebhookError(providerName, "missing_payment_id", errors.New("payment ID not found in webhook data"), rawWebhookData)
		return
	}

	// Get current payment status from provider
	currentStatus, err := h.paymentService.GetPaymentStatus(ctx, environment, providerName, provider.GetPaymentStatusRequest{
		PaymentID: paymentID,
	})
	if err != nil {
		h.logWebhookError(providerName, "status_check_failed", err, rawWebhookData)
		return
	}

	// Process based on payment status
	switch paymentData["status"] {
	case "success", "completed", "approved":
		h.processSuccessfulPayment(providerName, paymentID, paymentData, currentStatus)
	case "failed", "declined", "cancelled":
		h.processFailedPayment(providerName, paymentID, paymentData, currentStatus)
	case "refunded":
		h.processRefundedPayment(providerName, paymentID, paymentData, currentStatus)
	default:
		h.logWebhookInfo(providerName, paymentID, "unknown_status", paymentData)
	}
}

// Process successful payment webhooks
func (h *PaymentHandler) processSuccessfulPayment(providerName, paymentID string, webhookData map[string]string, currentStatus *provider.PaymentResponse) {

	// Here you could:
	// 1. Update local payment status
	// 2. Send confirmation emails
	// 3. Trigger fulfillment processes
	// 4. Update analytics
}

// Process failed payment webhooks
func (h *PaymentHandler) processFailedPayment(providerName, paymentID string, webhookData map[string]string, currentStatus *provider.PaymentResponse) {
	// Log failed payment
	errorMessage := webhookData["error"]
	if errorMessage == "" {
		errorMessage = "Unknown error"
	}

	logger.Warn("Payment failed via webhook", logger.LogContext{
		Provider: providerName,
		Fields: map[string]any{
			"payment_id": paymentID,
			"error":      errorMessage,
			"status":     "failed",
		},
	})

	// Here you could:
	// 1. Update payment status to failed
	// 2. Send failure notifications
	// 3. Trigger retry mechanisms
	// 4. Update fraud detection systems
}

// Process refund webhooks
func (h *PaymentHandler) processRefundedPayment(providerName, paymentID string, webhookData map[string]string, currentStatus *provider.PaymentResponse) {
	// Log refunded payment
	logger.Info("Payment refunded via webhook", logger.LogContext{
		Provider: providerName,
		Fields: map[string]any{
			"payment_id": paymentID,
			"status":     "refunded",
		},
	})

	// Here you could:
	// 1. Update payment status to refunded
	// 2. Process refund in accounting system
	// 3. Send refund confirmation
	// 4. Update customer balance
}

// Helper functions for webhook logging
func (h *PaymentHandler) logWebhookError(providerName, errorType string, err error, webhookData map[string]string) {
	logger.Error("Webhook processing error", err, logger.LogContext{
		Provider: providerName,
		Fields: map[string]any{
			"error_type":   errorType,
			"webhook_data": webhookData,
		},
	})
}

func (h *PaymentHandler) logWebhookInfo(providerName, paymentID, eventType string, webhookData map[string]string) {
	logger.Info("Webhook event processed", logger.LogContext{
		Provider: providerName,
		Fields: map[string]any{
			"payment_id":   paymentID,
			"event_type":   eventType,
			"webhook_data": webhookData,
		},
	})
}
