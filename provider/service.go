package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/mstgnz/gopay/infra/logger"
	"github.com/mstgnz/gopay/infra/middle"
)

// getTenantIDFromContext extracts and validates tenant ID from context
func getTenantIDFromContext(ctx context.Context) (int, error) {
	tenantIDStr, ok := ctx.Value(middle.TenantIDKey).(string)
	if !ok || tenantIDStr == "" {
		return 0, fmt.Errorf("tenant ID not found in context")
	}

	tenantID, err := strconv.Atoi(tenantIDStr)
	if err != nil {
		return 0, fmt.Errorf("invalid tenant ID format '%s': %v", tenantIDStr, err)
	}

	return tenantID, nil
}

// PaymentService manages payment operations through various providers
type PaymentService struct {
	logger   PaymentLogger
	recorder paymentRecorder
}

// NewPaymentService creates a new payment service. store keeps the payments rows; a payment whose
// row cannot be written is refused before the provider is called.
func NewPaymentService(logger PaymentLogger, store PaymentStore) *PaymentService {
	return &PaymentService{
		logger:   logger,
		recorder: paymentRecorder{store: store},
	}
}

// CreatePayment processes a payment using the specified provider
func (s *PaymentService) CreatePayment(ctx context.Context, environment, providerName string, request PaymentRequest) (*PaymentResponse, error) {

	// These refusals come before the request row exists, so these log lines are their only record.
	// check amount is greater than 1000 for installment payments
	if request.InstallmentCount > 1 && request.Amount < 1000 {
		err := errors.New("amount must be greater than 1000 for installment payments")
		logger.Warn("Payment start refused", logger.LogContext{
			TenantID: middle.GetTenantIDFromContext(ctx), Provider: providerName,
			Fields: map[string]any{"error": err.Error(), "installment_count": request.InstallmentCount},
		})
		return nil, err
	}

	tenantID, err := getTenantIDFromContext(ctx)
	if err != nil {
		logger.Error("Payment start without a valid tenant", err, logger.LogContext{Provider: providerName})
		return nil, err
	}

	request.TenantID = tenantID
	request.Environment = environment
	provider, err := GetProvider(tenantID, providerName, environment)
	if err != nil {
		logger.Error("Payment start could not load the provider", err, logger.LogContext{
			TenantID: strconv.Itoa(tenantID), Provider: providerName,
			Fields: map[string]any{"environment": environment},
		})
		return nil, err
	}

	// Determine method and endpoint
	method := "POST"
	endpoint := "/payment"
	if request.Use3D {
		endpoint = Start3DEndpoint
	}

	// Log request to database
	startTime := time.Now()
	logID, err := s.logger.LogRequest(ctx, tenantID, providerName, method, endpoint, request, request.ClientUserAgent, request.ClientIP)
	if err != nil {
		// Log error but continue with payment
		logger.Warn("Failed to log payment request", logger.LogContext{
			Provider: providerName,
			Fields: map[string]any{
				"error": err.Error(),
			},
		})
	}
	// required to add provider request to client request
	request.LogID = logID

	channel := ChannelCard
	if request.Use3D {
		channel = ChannelCard3D
	}
	rowID, err := s.recorder.open(ctx, NewPaymentRecord{
		TenantID: tenantID, Provider: providerName, Environment: environment, Channel: channel,
		ConsumerReference: consumerReference(request), Amount: request.Amount, Currency: request.Currency,
		Installment: request.InstallmentCount, StartLogID: logID,
	})
	if err != nil {
		if logID > 0 {
			if logErr := s.logger.LogError(ctx, logID, providerErrorCode(err, "PAYMENT_RECORD_ERROR"), err.Error(), time.Since(startTime).Milliseconds()); logErr != nil {
				logger.Warn("Failed to log payment record error", logger.LogContext{
					Provider: providerName,
					Fields:   map[string]any{"log_id": logID, "error": logErr.Error()},
				})
			}
		}
		return nil, err
	}

	// Process payment
	var response *PaymentResponse
	if request.Use3D {
		response, err = provider.Create3DPayment(ctx, request)
	} else {
		response, err = provider.CreatePayment(ctx, request)
	}
	if err == nil && response != nil {
		applyStartContract(response, request.Use3D, request.Amount, request.Currency)
	}
	s.recorder.record(ctx, providerName, rowID, startEvent(response, err, logID))

	// Preserve session ID in response
	if response != nil {
		response.SessionID = request.SessionID
	}

	// Calculate processing time
	processingMs := time.Since(startTime).Milliseconds()

	// Log response or error
	if logID > 0 {
		if err != nil {
			// Log error
			if logErr := s.logger.LogError(ctx, logID, providerErrorCode(err, "PROVIDER_ERROR"), err.Error(), processingMs); logErr != nil {
				logger.Warn("Failed to log payment error", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id": logID,
						"error":  logErr.Error(),
					},
				})
			}
		} else {
			// Log successful response
			if logErr := s.logger.LogResponse(ctx, logID, response, processingMs); logErr != nil {
				logger.Warn("Failed to log payment response", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id": logID,
						"error":  logErr.Error(),
					},
				})
			}
		}
	}

	return response, err
}

// callbackLogRequest is the callback row's logged request: GoPay's values at the top level, the payer's
// form only under CallbackFormKey, so no log lookup can read a value the payer chose.
func callbackLogRequest(gopay, form map[string]string) map[string]any {
	req := make(map[string]any, len(gopay)+1)
	for k, v := range gopay {
		req[k] = v
	}
	req[CallbackFormKey] = form
	return req
}

// Complete3DPayment completes a 3D secure payment after user authentication
func (s *PaymentService) Complete3DPayment(ctx context.Context, providerName, state string, data map[string]string) (*PaymentResponse, error) {
	callbackState, err := HandleCallbackState(ctx, providerName, state)
	if err != nil {
		return nil, err
	}

	provider, err := GetProvider(callbackState.TenantID, providerName, callbackState.Environment)
	if err != nil {
		return nil, err
	}

	// data holds every field the payer's browser posted; the provider reads them with GoPay's values on top.
	form := maps.Clone(data)
	gopay := map[string]string{
		"currency":  callbackState.Currency,
		"clientIp":  callbackState.ClientIP,
		"paymentId": callbackState.PaymentID,
		"amount":    fmt.Sprintf("%.2f", callbackState.Amount),
	}
	maps.Copy(data, gopay)
	// The state carries the start's log id; the completion's own log id replaces it below.
	startLogID := callbackState.LogID

	startTime := time.Now()
	logID, err := s.logger.LogRequest(ctx, callbackState.TenantID, providerName, "POST", Complete3DEndpoint, callbackLogRequest(gopay, form), "", "")
	if err != nil {
		logger.Warn("Failed to log 3D completion request", logger.LogContext{
			Provider: providerName,
			Fields: map[string]any{
				"payment_id": callbackState.PaymentID,
				"error":      err.Error(),
			},
		})
	}
	callbackState.LogID = logID

	response, err := provider.Complete3DPayment(ctx, callbackState, data)
	if err == nil && response != nil {
		applyCallbackContract(response, callbackState)
	}
	s.recordCallback(ctx, providerName, callbackState, startLogID, logID, response, err)

	// Restore session ID from callback state
	if response != nil {
		response.SessionID = callbackState.SessionID
	}

	processingMs := time.Since(startTime).Milliseconds()

	if logID > 0 {
		if err != nil {
			if logErr := s.logger.LogError(ctx, logID, providerErrorCode(err, "3D_COMPLETION_ERROR"), err.Error(), processingMs); logErr != nil {
				logger.Warn("Failed to log 3D completion error", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id":     logID,
						"payment_id": callbackState.PaymentID,
						"error":      logErr.Error(),
					},
				})
			}
		} else {
			if logErr := s.logger.LogResponse(ctx, logID, response, processingMs); logErr != nil {
				logger.Warn("Failed to log 3D completion response", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id":     logID,
						"payment_id": callbackState.PaymentID,
						"error":      logErr.Error(),
					},
				})
			}
		}
	}

	return response, err
}

// GetPaymentStatus retrieves the current status of a payment
func (s *PaymentService) GetPaymentStatus(ctx context.Context, environment, providerName string, request GetPaymentStatusRequest) (*PaymentResponse, error) {
	tenantID, err := getTenantIDFromContext(ctx)
	if err != nil {
		return nil, err
	}
	provider, err := GetProvider(tenantID, providerName, environment)
	if err != nil {
		return nil, err
	}

	startTime := time.Now()
	logID, err := s.logger.LogRequest(ctx, tenantID, providerName, "GET", "/payment/status", request, "", "")
	if err != nil {
		logger.Warn("Failed to log status request", logger.LogContext{
			Provider: providerName,
			Fields: map[string]any{
				"payment_id": request.PaymentID,
				"error":      err.Error(),
			},
		})
	}

	request.LogID = logID
	response, err := provider.GetPaymentStatus(ctx, request)
	if err == nil && response != nil {
		key := PaymentKey{TenantID: tenantID, Provider: providerName, Environment: environment, ProviderPaymentID: request.PaymentID}
		row := s.recorder.find(ctx, key)
		s.recorder.applyStatusContract(ctx, provider, key, row, response)
		s.recordStatus(ctx, providerName, row, logID, response)
	}

	processingMs := time.Since(startTime).Milliseconds()

	if logID > 0 {
		if err != nil {
			if logErr := s.logger.LogError(ctx, logID, providerErrorCode(err, "STATUS_ERROR"), err.Error(), processingMs); logErr != nil {
				logger.Warn("Failed to log status error", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id":     logID,
						"payment_id": request.PaymentID,
						"error":      logErr.Error(),
					},
				})
			}
		} else {
			if logErr := s.logger.LogResponse(ctx, logID, response, processingMs); logErr != nil {
				logger.Warn("Failed to log status response", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id":     logID,
						"payment_id": request.PaymentID,
						"error":      logErr.Error(),
					},
				})
			}
		}
	}

	return response, err
}

// CancelPayment cancels a payment
func (s *PaymentService) CancelPayment(ctx context.Context, environment, providerName string, request CancelRequest) (*PaymentResponse, error) {
	tenantID, err := getTenantIDFromContext(ctx)
	if err != nil {
		return nil, err
	}
	provider, err := GetProvider(tenantID, providerName, environment)
	if err != nil {
		return nil, err
	}

	startTime := time.Now()
	logID, err := s.logger.LogRequest(ctx, tenantID, providerName, "POST", "/payment/cancel", request, "", "")
	if err != nil {
		logger.Warn("Failed to log cancel request", logger.LogContext{
			Provider: providerName,
			Fields: map[string]any{
				"payment_id": request.PaymentID,
				"reason":     request.Reason,
				"error":      err.Error(),
			},
		})
	}

	request.LogID = logID
	key := PaymentKey{TenantID: tenantID, Provider: providerName, Environment: environment, ProviderPaymentID: request.PaymentID}
	opID, replay, guardErr := s.recorder.beginOperation(ctx, provider, key, OperationCancel, nil, logID)
	if guardErr != nil {
		s.logOperationRefusal(ctx, logID, "CANCEL_REFUSED", guardErr, startTime)
		return nil, guardErr
	}
	if replay {
		now := time.Now()
		resp := &PaymentResponse{
			Success: true, Status: StatusCancelled, PaymentID: request.PaymentID,
			Message: "Payment was already cancelled", SystemTime: &now,
		}
		applyCancelContract(resp, request.PaymentID, s.recorder.find(ctx, key))
		s.logReplay(ctx, logID, resp, startTime)
		return resp, nil
	}

	response, err := provider.CancelPayment(ctx, request)
	s.recorder.finishOperation(ctx, providerName, opID,
		operationOutcome(response != nil && response.Success, response != nil && response.Declined, err))
	row := s.recorder.find(ctx, key)
	if err == nil && response != nil {
		applyCancelContract(response, request.PaymentID, row)
	}
	if row.ID > 0 {
		success, code := false, ""
		if response != nil {
			success, code = response.Success, response.ErrorCode
		}
		s.recorder.record(ctx, providerName, row.ID, operationEvent(EventCancel, StatusCancelled, success, code, nil, logID, err))
	}

	processingMs := time.Since(startTime).Milliseconds()

	if logID > 0 {
		if err != nil {
			if logErr := s.logger.LogError(ctx, logID, providerErrorCode(err, "CANCEL_ERROR"), err.Error(), processingMs); logErr != nil {
				logger.Warn("Failed to log cancel error", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id":     logID,
						"payment_id": request.PaymentID,
						"error":      logErr.Error(),
					},
				})
			}
		} else {
			if logErr := s.logger.LogResponse(ctx, logID, response, processingMs); logErr != nil {
				logger.Warn("Failed to log cancel response", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id":     logID,
						"payment_id": request.PaymentID,
						"error":      logErr.Error(),
					},
				})
			}
		}
	}

	return response, err
}

// RefundPayment issues a refund for a payment
func (s *PaymentService) RefundPayment(ctx context.Context, environment, providerName string, request RefundRequest) (*RefundResponse, error) {
	tenantID, err := getTenantIDFromContext(ctx)
	if err != nil {
		return nil, err
	}
	provider, err := GetProvider(tenantID, providerName, environment)
	if err != nil {
		return nil, err
	}

	startTime := time.Now()
	logID, err := s.logger.LogRequest(ctx, tenantID, providerName, "POST", "/payment/refund", request, "", "")
	if err != nil {
		logger.Warn("Failed to log refund request", logger.LogContext{
			Provider: providerName,
			Fields: map[string]any{
				"payment_id": request.PaymentID,
				"error":      err.Error(),
			},
		})
	}

	request.LogID = logID
	key := PaymentKey{TenantID: tenantID, Provider: providerName, Environment: environment, ProviderPaymentID: request.PaymentID}
	// 0 asks some providers for a full refund; the amount is then unknown, not zero.
	var amount *float64
	if request.RefundAmount != 0 {
		amount = &request.RefundAmount
	}
	opID, replay, guardErr := s.recorder.beginOperation(ctx, provider, key, OperationRefund, amount, logID)
	if guardErr != nil {
		s.logOperationRefusal(ctx, logID, "REFUND_REFUSED", guardErr, startTime)
		return nil, guardErr
	}
	if replay {
		now := time.Now()
		resp := &RefundResponse{
			Success: true, PaymentID: request.PaymentID, RefundAmount: request.RefundAmount,
			Status: "refunded", Message: "Refund was already completed", SystemTime: &now,
		}
		s.logReplay(ctx, logID, resp, startTime)
		return resp, nil
	}

	response, err := provider.RefundPayment(ctx, request)
	s.recorder.finishOperation(ctx, providerName, opID,
		operationOutcome(response != nil && response.Success, response != nil && response.Declined, err))
	if err == nil && response != nil {
		applyRefundContract(response, request)
	}
	if row := s.recorder.find(ctx, key); row.ID > 0 {
		success, code := false, ""
		if response != nil {
			success, code = response.Success, response.ErrorCode
		}
		event := operationEvent(EventRefund, StatusRefunded, success, code, amount, logID, err)
		s.recorder.record(ctx, providerName, row.ID, s.recorder.refundEvent(ctx, key, row, event))
	}

	processingMs := time.Since(startTime).Milliseconds()

	if logID > 0 {
		if err != nil {
			if logErr := s.logger.LogError(ctx, logID, providerErrorCode(err, "REFUND_ERROR"), err.Error(), processingMs); logErr != nil {
				logger.Warn("Failed to log refund error", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id":     logID,
						"payment_id": request.PaymentID,
						"error":      logErr.Error(),
					},
				})
			}
		} else {
			if logErr := s.logger.LogResponse(ctx, logID, response, processingMs); logErr != nil {
				logger.Warn("Failed to log refund response", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id":     logID,
						"payment_id": request.PaymentID,
						"error":      logErr.Error(),
					},
				})
			}
		}
	}

	return response, err
}

func (s *PaymentService) GetInstallmentCount(ctx context.Context, environment, providerName string, request InstallmentInquireRequest) (InstallmentInquireResponse, error) {
	tenantID, err := getTenantIDFromContext(ctx)
	if err != nil {
		return InstallmentInquireResponse{}, err
	}
	provider, err := GetProvider(tenantID, providerName, environment)
	if err != nil {
		return InstallmentInquireResponse{}, err
	}

	startTime := time.Now()
	logID, err := s.logger.LogRequest(ctx, tenantID, providerName, "POST", "/payment/installment", request, "", "")
	if err != nil {
		logger.Warn("Failed to log installment count request", logger.LogContext{
			Provider: providerName,
			Fields: map[string]any{
				"error": err.Error(),
			},
		})
	}

	request.LogID = logID
	response, err := provider.GetInstallmentCount(ctx, request)

	processingMs := time.Since(startTime).Milliseconds()

	if logID > 0 {
		if err != nil {
			if logErr := s.logger.LogError(ctx, logID, providerErrorCode(err, "INSTALLMENT_COUNT_ERROR"), err.Error(), processingMs); logErr != nil {
				logger.Warn("Failed to log installment count error", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id": logID,
						"error":  logErr.Error(),
					},
				})
			}
		} else {
			if logErr := s.logger.LogResponse(ctx, logID, response, processingMs); logErr != nil {
				logger.Warn("Failed to log installment count response", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id": logID,
						"error":  logErr.Error(),
					},
				})
			}
		}
	}

	return response, err
}

func (s *PaymentService) GetCommission(ctx context.Context, environment, providerName string, request CommissionRequest) (CommissionResponse, error) {
	tenantID, err := getTenantIDFromContext(ctx)
	if err != nil {
		return CommissionResponse{}, err
	}
	provider, err := GetProvider(tenantID, providerName, environment)
	if err != nil {
		return CommissionResponse{}, err
	}

	if request.BinValue == "" {
		return CommissionResponse{}, errors.New("bin value is required")
	}

	if request.InstallmentCount == 0 {
		return CommissionResponse{}, errors.New("installment count is required")
	}

	if request.Amount == 0 {
		return CommissionResponse{}, errors.New("amount is required")
	}

	startTime := time.Now()
	logID, err := s.logger.LogRequest(ctx, tenantID, providerName, "POST", "/payment/commission", request, "", "")
	if err != nil {
		logger.Warn("Failed to log commission request", logger.LogContext{
			Provider: providerName,
			Fields: map[string]any{
				"error": err.Error(),
			},
		})
	}

	request.LogID = logID
	response, err := provider.GetCommission(ctx, request)

	processingMs := time.Since(startTime).Milliseconds()

	if logID > 0 {
		if err != nil {
			if logErr := s.logger.LogError(ctx, logID, providerErrorCode(err, "COMMISSION_ERROR"), err.Error(), processingMs); logErr != nil {
				logger.Warn("Failed to log commission error", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id": logID,
						"error":  logErr.Error(),
					},
				})
			}
		} else {
			if logErr := s.logger.LogResponse(ctx, logID, response, processingMs); logErr != nil {
				logger.Warn("Failed to log commission response", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id": logID,
						"error":  logErr.Error(),
					},
				})
			}
		}
	}

	return response, err
}

// ValidateWebhook validates an incoming webhook notification
func (s *PaymentService) ValidateWebhook(ctx context.Context, environment, providerName string, data, headers map[string]string) (bool, map[string]string, error) {
	tenantID, err := getTenantIDFromContext(ctx)
	if err != nil {
		return false, nil, err
	}
	provider, err := GetProvider(tenantID, providerName, environment)
	if err != nil {
		return false, nil, err
	}

	startTime := time.Now()
	webhookData := map[string]any{
		"data":    data,
		"headers": headers,
	}
	logID, err := s.logger.LogRequest(ctx, tenantID, providerName, "POST", "/webhook", webhookData, "", "")
	if err != nil {
		logger.Warn("Failed to log webhook request", logger.LogContext{
			Provider: providerName,
			Fields: map[string]any{
				"error": err.Error(),
			},
		})
	}

	valid, result, err := provider.ValidateWebhook(ctx, data, headers)

	processingMs := time.Since(startTime).Milliseconds()

	if logID > 0 {
		webhookResult := map[string]any{
			"valid":  valid,
			"result": result,
		}

		if err != nil {
			if logErr := s.logger.LogError(ctx, logID, "WEBHOOK_ERROR", err.Error(), processingMs); logErr != nil {
				logger.Warn("Failed to log webhook error", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id": logID,
						"error":  logErr.Error(),
					},
				})
			}
		} else {
			if logErr := s.logger.LogResponse(ctx, logID, webhookResult, processingMs); logErr != nil {
				logger.Warn("Failed to log webhook response", logger.LogContext{
					Provider: providerName,
					Fields: map[string]any{
						"log_id": logID,
						"error":  logErr.Error(),
					},
				})
			}
		}
	}

	return valid, result, err
}
