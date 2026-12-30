package paycell

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/infra/logger"
	"github.com/mstgnz/gopay/provider"
)

const (
	// API URLs
	apiSandboxURL    = "https://tpay-test.turkcell.com.tr"
	apiProductionURL = "https://tpay.turkcell.com.tr"

	// Payment Management URLs (different domain for 3D secure)
	paymentManagementSandboxURL    = "https://omccstb.turkcell.com.tr"
	paymentManagementProductionURL = "https://epayment.turkcell.com.tr"

	// API Endpoints - Provision Services
	endpointProvision               = "/tpay/provision/services/restful/getCardToken/provision/"
	endpointInquire                 = "/tpay/provision/services/restful/getCardToken/inquire/"
	endpointReverse                 = "/tpay/provision/services/restful/getCardToken/reverse/"
	endpointRefund                  = "/tpay/provision/services/restful/getCardToken/refund/"
	endpointGetThreeDSession        = "/tpay/provision/services/restful/getCardToken/getThreeDSession/"
	endpointGetThreeDSessionResult  = "/tpay/provision/services/restful/getCardToken/getThreeDSessionResult/"
	endpointGetCards                = "/tpay/provision/services/restful/getCardToken/getCards/"
	endpointRegisterCard            = "/tpay/provision/services/restful/getCardToken/registerCard/"
	endpointUpdateCard              = "/tpay/provision/services/restful/getCardToken/updateCard/"
	endpointDeleteCard              = "/tpay/provision/services/restful/getCardToken/deleteCard/"
	endpointGetCardBinInformation   = "/tpay/provision/services/restful/getCardToken/getCardBinInformation/"
	endpointGetPaymentMethods       = "/tpay/provision/services/restful/getCardToken/getPaymentMethods/"
	endpointSummaryReconciliation   = "/tpay/provision/services/restful/getCardToken/summaryReconciliation/"
	endpointGetProvisionHistory     = "/tpay/provision/services/restful/getCardToken/getProvisionHistory/"
	endpointProvisionForMarketPlace = "/tpay/provision/services/restful/getCardToken/provisionForMarketPlace/"
	endpointOpenMobilePayment       = "/tpay/provision/services/restful/getCardToken/openMobilePayment/"
	endpointSendOTP                 = "/tpay/provision/services/restful/getCardToken/sendOTP/"
	endpointValidateOTP             = "/tpay/provision/services/restful/getCardToken/validateOTP/"
	endpointProvisionAll            = "/tpay/provision/services/restful/getCardToken/provisionAll/"
	endpointInquireAll              = "/tpay/provision/services/restful/getCardToken/inquireAll/"
	endpointRefundAll               = "/tpay/provision/services/restful/getCardToken/refundAll/"
	endpointGetPrepaidCommission    = "/tpay/provision/services/restful/getCardToken/getPrepaidCommission/"

	// Payment Management Endpoints (for 3D secure)
	endpointGetCardTokenSecure = "/paymentmanagement/rest/getCardTokenSecure"
	endpointThreeDSecure       = "/paymentmanagement/rest/threeDSecure"

	// Paycell Status Codes
	statusSuccess    = "SUCCESS"
	statusPending    = "PENDING"
	statusWaiting    = "WAITING"
	statusFailed     = "FAILED"
	statusCancelled  = "CANCELLED"
	statusRefunded   = "REFUNDED"
	statusProcessing = "PROCESSING"

	// Paycell Response Codes
	responseCodeSuccess       = "0"
	responseCodeError         = "1"
	responseCodeOrderNotFound = "2013" // status query before the order is queryable (transient)
	responseCodeProcessing    = "3023" // transaction is still being processed (transient)
	responseCodeNoLimit       = "4001" // the card has no limit left

	// errorCodeThreeDSessionExpired is GoPay's own code, not Paycell's: the 3D page was abandoned
	// and its callback can no longer be accepted.
	errorCodeThreeDSessionExpired = "3D_SESSION_EXPIRED"

	// Test constants from official PHP implementation
	testPrefix          = "666"
	testApplicationName = "PAYCELLTEST"
	testApplicationPwd  = "PaycellTestPassword"
	testSecureCode      = "PAYCELL12345"
	testMerchantCode    = "9998"
	testEulaID          = "17"
)

type TestCard struct {
	CardNumber  string
	ExpireMonth string
	ExpireYear  string
	CVV         string
}

var testCards = []TestCard{
	{
		CardNumber:  "4355084355084358",
		ExpireMonth: "12",
		ExpireYear:  "26",
		CVV:         "000",
	},
	{
		CardNumber:  "5571135571135575",
		ExpireMonth: "12",
		ExpireYear:  "26",
		CVV:         "000",
	},
	{
		CardNumber:  "4546711234567894",
		ExpireMonth: "12",
		ExpireYear:  "26",
		CVV:         "000",
	},
	{
		CardNumber:  "4508034508034509",
		ExpireMonth: "12",
		ExpireYear:  "26",
		CVV:         "000",
	},
	{
		CardNumber:  "5528790000000008",
		ExpireMonth: "12",
		ExpireYear:  "26",
		CVV:         "001",
	},
}

// PaycellProvider implements the provider.PaymentProvider interface for Paycell
type PaycellProvider struct {
	username                string
	password                string
	merchantID              string
	secureCode              string // Paycell secure code for hash generation
	eulaID                  string // Paycell EULA (terms) id, required by registerCard
	baseURL                 string
	paymentManagementURL    string // For 3D secure operations
	gopayBaseURL            string // GoPay's own base URL for callbacks
	isProduction            bool
	tenantID                int // scopes every log lookup; 0 makes them fail
	logID                   int64
	phoneNumber             string
	clientIP                string
	httpClient              *provider.ProviderHTTPClient
	paymentManagementClient *provider.ProviderHTTPClient

	// compensationEnabled turns on the provisionAll timeout compensation in compensation.go.
	// Off unless the tenant config says compensationEnabled=true.
	compensationEnabled bool
	timing              compensationTiming

	// logWriter is nil in production. Tests set it to capture what would be written, because
	// the real writer reaches the database through config.App(), which aborts the process when
	// Postgres is unreachable.
	logWriter func(kind string, payload map[string]any, logID int64)

	// logReader is nil in production, for the same reason as logWriter. Status, 3D completion,
	// cancel and refund read through it.
	logReader paymentLogReader
}

// paymentLogReader reads values back out of a payment's log rows, plus the phase of its callback. A
// value no row holds is an error wrapping provider.ErrLogValueNotFound.
type paymentLogReader interface {
	// value is the recursive any-depth lookup; nested and object read one exact path, from the
	// 3D callback row too when its payment_id was blanked.
	value(paymentID, key string) (string, error)
	nested(paymentID, parentKey, childKey string) (string, error)
	object(paymentID, key string) (string, error)
	// callbackRequest is the request JSON of the newest 3D callback row, found even when its
	// payment_id was blanked.
	callbackRequest(paymentID string) (string, error)
	// callbackPhase says whether the payment's callback was accepted, can still come, or cannot.
	callbackPhase(ctx context.Context, paymentID string) (provider.CallbackPhase, error)
}

// dbLogReader reads the rows of one tenant only.
type dbLogReader struct{ tenantID int }

func (r dbLogReader) value(paymentID, key string) (string, error) {
	return provider.GetProviderRequestFromLogWithPaymentID(r.tenantID, "paycell", paymentID, key)
}

// nested and object also read the 3D callback row: a provision sent from a failed callback is logged
// only there.
func (r dbLogReader) nested(paymentID, parentKey, childKey string) (string, error) {
	return provider.GetPaymentNestedRequestValueFromLog(r.tenantID, "paycell", paymentID, parentKey, childKey)
}

func (r dbLogReader) object(paymentID, key string) (string, error) {
	return provider.GetPaymentRequestObjectFromLog(r.tenantID, "paycell", paymentID, key)
}

func (r dbLogReader) callbackRequest(paymentID string) (string, error) {
	return provider.GetThreeDCallbackRequest(r.tenantID, "paycell", paymentID)
}

func (r dbLogReader) callbackPhase(ctx context.Context, paymentID string) (provider.CallbackPhase, error) {
	return provider.CallbackStateOf(ctx, r.tenantID, "paycell", paymentID)
}

func (p *PaycellProvider) logs() paymentLogReader {
	if p.logReader != nil {
		return p.logReader
	}
	return dbLogReader{tenantID: p.tenantID}
}

// logRequest appends one provider request or response to the payment's log row.
func (p *PaycellProvider) logRequest(kind string, payload map[string]any, logID int64) {
	if p.logWriter != nil {
		p.logWriter(kind, payload, logID)
		return
	}
	_ = provider.AddProviderRequestToClientRequest("paycell", kind, payload, logID)
}

// NewProvider creates a new Paycell payment provider
func NewProvider() provider.PaymentProvider {
	return &PaycellProvider{}
}

// Clone returns a per-request copy. See provider.PaymentProvider.Clone. Paycell needs this more
// than the others: CancelPayment and RefundPayment write p.phoneNumber and read it back a few
// lines later, so a concurrent request on the shared instance could send a reverse for one
// subscriber under another subscriber's msisdn.
func (p *PaycellProvider) Clone() provider.PaymentProvider {
	c := *p
	return &c
}

// GetRequiredConfig returns the configuration fields required for Paycell
func (p *PaycellProvider) GetRequiredConfig(environment string) []provider.ConfigField {
	return []provider.ConfigField{
		{
			Key:         "username",
			Required:    true,
			Type:        "string",
			Description: "Paycell API Username (provided by Paycell)",
			Example:     "PAYCELL_USERNAME",
			MinLength:   3,
			MaxLength:   50,
		},
		{
			Key:         "password",
			Required:    true,
			Type:        "string",
			Description: "Paycell API Password (provided by Paycell)",
			Example:     "PAYCELL_PASSWORD",
			MinLength:   6,
			MaxLength:   100,
		},
		{
			Key:         "merchantId",
			Required:    true,
			Type:        "string",
			Description: "Paycell Merchant ID (provided by Paycell)",
			Example:     "123456789",
			MinLength:   5,
			MaxLength:   20,
		},
		{
			Key:         "secureCode",
			Required:    true,
			Type:        "string",
			Description: "Paycell Secure Code (provided by Paycell)",
			Example:     "PAYCELL12345",
			MinLength:   10,
			MaxLength:   100,
		},
		{
			Key:         "eulaId",
			Required:    false,
			Type:        "string",
			Description: "Paycell EULA (terms) id, required only for card registration (provided by Paycell)",
			Example:     "17",
			MaxLength:   20,
		},
		{
			Key:         "compensationEnabled",
			Required:    false,
			Type:        "boolean",
			Description: "Send reverse/refundAll when a provisionAll times out and inquireAll shows the money was captured (default off)",
			Example:     "true",
			MaxLength:   5,
		},
		{
			Key:         "environment",
			Required:    true,
			Type:        "string",
			Description: "Environment setting (sandbox or production)",
			Example:     "sandbox",
			Pattern:     "^(sandbox|production)$",
		},
	}
}

// ValidateConfig validates the provided configuration against Paycell requirements
func (p *PaycellProvider) ValidateConfig(config map[string]string) error {
	requiredFields := p.GetRequiredConfig(config["environment"])
	return provider.ValidateConfigFields("paycell", config, requiredFields)
}

// Initialize sets up the Paycell payment provider with authentication credentials
func (p *PaycellProvider) Initialize(conf map[string]string) error {
	p.username = conf["username"]
	p.password = conf["password"]
	p.merchantID = conf["merchantId"]
	p.secureCode = conf["secureCode"]
	p.eulaID = conf["eulaId"] // optional, only needed for card registration
	p.compensationEnabled = conf["compensationEnabled"] == "true"
	p.timing = defaultCompensationTiming()
	p.tenantID = provider.TenantIDFromConfig(conf)

	if p.username == "" || p.password == "" || p.merchantID == "" || p.secureCode == "" {
		return errors.New("paycell: username, password, merchantId and secureCode are required")
	}

	p.gopayBaseURL = config.GetEnv("APP_URL", "http://localhost:9999")

	p.isProduction = conf["environment"] == "production"
	if p.isProduction {
		p.baseURL = apiProductionURL
		p.paymentManagementURL = paymentManagementProductionURL
	} else {
		p.baseURL = apiSandboxURL
		p.paymentManagementURL = paymentManagementSandboxURL
	}

	// Initialize HTTP clients
	p.httpClient = provider.NewProviderHTTPClient(provider.CreateHTTPClientConfig(p.baseURL, p.isProduction))
	p.paymentManagementClient = provider.NewProviderHTTPClient(provider.CreateHTTPClientConfig(p.paymentManagementURL, p.isProduction))

	return nil
}

// GetInstallmentCount returns the installment count for a payment
func (p *PaycellProvider) GetInstallmentCount(ctx context.Context, request provider.InstallmentInquireRequest) (provider.InstallmentInquireResponse, error) {
	return provider.InstallmentInquireResponse{}, nil
}

// CreatePayment makes a non-3D payment request
func (p *PaycellProvider) CreatePayment(ctx context.Context, request provider.PaymentRequest) (*provider.PaymentResponse, error) {
	p.clientIP = request.ClientIP
	p.logID = request.LogID
	if err := p.validatePaymentRequest(request, false); err != nil {
		return nil, fmt.Errorf("paycell: invalid payment request: %w", err)
	}

	return p.processPayment(ctx, request, false)
}

// Create3DPayment starts a 3D secure payment process
func (p *PaycellProvider) Create3DPayment(ctx context.Context, request provider.PaymentRequest) (*provider.PaymentResponse, error) {
	p.clientIP = request.ClientIP
	p.logID = request.LogID
	if err := p.validatePaymentRequest(request, true); err != nil {
		return nil, fmt.Errorf("paycell: invalid 3D payment request: %w", err)
	}

	return p.processPayment(ctx, request, true)
}

// Complete3DPayment completes a 3D secure payment after user authentication
func (p *PaycellProvider) Complete3DPayment(ctx context.Context, callbackState *provider.CallbackState, data map[string]string) (*provider.PaymentResponse, error) {
	p.logID = callbackState.LogID
	p.clientIP = callbackState.ClientIP

	// Detect saved-card 3D flow: if a saved cardId was logged for this 3D session, complete with
	// the saved cardId (no one-off card token). Token flow below is unchanged when no cardId.
	savedCardID, _ := p.logs().value(callbackState.PaymentID, "savedCardId")

	var cardToken string
	var err error
	if savedCardID == "" {
		cardToken, err = p.logs().value(callbackState.PaymentID, "cardToken")
		if err != nil {
			return nil, fmt.Errorf("failed to get card token: %s %w", callbackState.PaymentID, err)
		}
	}

	msisdn, err := p.logs().value(callbackState.PaymentID, "msisdn")
	if err != nil {
		return nil, fmt.Errorf("failed to get phone number: %s %w", callbackState.PaymentID, err)
	}
	p.phoneNumber = msisdn

	// sadece 3D doğrulama sonucu
	threeDSessionResp, err := p.threeDSessionResult(ctx, callbackState)
	if err != nil {
		return nil, err
	}
	success := threeDSessionResp.ThreeDOperationResult.ThreeDResult == "0"
	var status provider.PaymentStatus
	if success {
		status = provider.StatusSuccessful
	} else {
		status = provider.StatusFailed
	}

	// Convert to standard payment response
	now := time.Now()
	response := &provider.PaymentResponse{
		Success:          success,
		Status:           status,
		PaymentID:        callbackState.PaymentID,
		TransactionID:    threeDSessionResp.ThreeDOperationResult.ResponseHeader.TransactionID,
		Amount:           callbackState.Amount,
		Currency:         callbackState.Currency,
		SystemTime:       &now,
		ProviderResponse: threeDSessionResp,
	}

	// Set status and message based on 3D result
	if threeDSessionResp.ThreeDOperationResult.ThreeDResult == "0" {
		response.Status = provider.StatusSuccessful
		response.Message = threeDSessionResp.ThreeDOperationResult.ThreeDResultDescription
	} else {
		response.Status = provider.StatusFailed
		response.Message = threeDFailureMessage(threeDSessionResp)
		response.ErrorCode = threeDSessionResp.ThreeDOperationResult.ThreeDResult
	}

	if response.Success {

		if savedCardID != "" {
			// Saved-card 3D completion: provision with cardId (no cardToken).
			_, err = p.provisionAllWithCardId(ctx, provider.SavedCardPaymentRequest{
				Amount:           callbackState.Amount,
				Currency:         callbackState.Currency,
				MSISDN:           msisdn,
				ProviderCardID:   savedCardID,
				InstallmentCount: callbackState.Installment,
			}, callbackState.PaymentID)
		} else {
			// ödemeyi tamamla
			request := provider.PaymentRequest{
				Amount:   callbackState.Amount,
				Currency: callbackState.Currency,
				Customer: provider.Customer{
					PhoneNumber: msisdn,
				},
				InstallmentCount: callbackState.Installment,
			}
			_, err = p.provisionAll(ctx, request, cardToken, callbackState.PaymentID)
		}
		if err != nil {
			return nil, err
		}

		// GetPaymentStatus binds the log row it is given; this completion's row, not none.
		response, err = p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{
			PaymentID: callbackState.PaymentID,
			LogID:     p.logID,
		})
		if err != nil {
			return nil, err
		}
	}

	response.Currency = callbackState.Currency
	response.Amount = callbackState.Amount
	response.PaymentID = callbackState.PaymentID
	response.RedirectURL = callbackState.OriginalCallback

	return response, nil
}

// GetPaymentStatus retrieves the current status of a payment
func (p *PaycellProvider) GetPaymentStatus(ctx context.Context, request provider.GetPaymentStatusRequest) (*provider.PaymentResponse, error) {
	if request.PaymentID == "" {
		return nil, errors.New("paycell: paymentID is required")
	}

	// Bind the log row so the inquire request/response are persisted. Without this p.logID stays
	// 0 and logRequest updates no row, leaving standalone status queries
	// with only the bare paymentId logged (no visibility into what was sent to Paycell).
	p.logID = request.LogID

	// Get the reference number from the actual provision request specifically. A generic
	// recursive lookup returns an arbitrary "referenceNumber" among several stored in the log
	// (both providerProvisionRequest and providerInquireRequest carry one), which makes the
	// inquire query target the wrong order and Paycell returns "Order is not found" (2013).
	originalReferenceNumber, err := p.logs().nested(request.PaymentID, "providerProvisionRequest", "referenceNumber")
	if errors.Is(err, provider.ErrLogValueNotFound) {
		return p.statusWithoutProvision(ctx, request.PaymentID, err)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get reference number: %s %w", request.PaymentID, err)
	}

	// amount and cardToken are deliberately not read here. inquireAll's request body is
	// paymentMethodType, merchantCode, originalReferenceNumber, referenceNumber and msisdn;
	// neither field is part of it, so Paycell ignored them. The proof is in the logs: every
	// inquire we ever sent carried amount in TRY with a decimal point ("103412.6") while
	// Paycell requires kuruş with no separator ("10341260"), and the queries still succeeded.
	//
	// Dropping them also removes two failure modes. Both lookups returned an error when the
	// key was missing, failing a status query over a value Paycell never read. And "amount"
	// resolved through a recursive any-key search that finds four different representations
	// of the same figure in one payment's log, picked with LIMIT 1 and no ORDER BY.
	msisdn, err := p.logs().value(request.PaymentID, "msisdn")
	if err != nil {
		return nil, fmt.Errorf("failed to get msisdn: %s %w", request.PaymentID, err)
	}

	resp, err := p.inquireAll(ctx, originalReferenceNumber, msisdn)
	if err != nil {
		return nil, err
	}
	inquireResp := *resp

	// Any other code refuses the inquiry itself and says nothing about the sale, so it is no status.
	header := inquireResp.ResponseHeader
	switch header.ResponseCode {
	case responseCodeSuccess, responseCodeOrderNotFound, responseCodeProcessing:
	default:
		return nil, fmt.Errorf("paycell: status inquiry of %s refused: %s - %s", request.PaymentID, header.ResponseCode, header.ResponseDescription)
	}

	// Convert to standard payment response
	now := time.Now()
	response := &provider.PaymentResponse{
		Success:          inquireResp.ResponseHeader.ResponseCode == "0",
		PaymentID:        request.PaymentID,
		TransactionID:    inquireResp.ResponseHeader.TransactionID,
		SystemTime:       &now,
		Currency:         "TRY",
		ProviderResponse: inquireResp,
	}

	// The provision list holds the payment's result; the header only says the inquiry itself worked,
	// and inquireAll leaves the top-level status empty.
	if response.Success {
		response.Message = inquireResp.ResponseHeader.ResponseDescription
		p.applyProvisions(inquireResp.ProvisionList, response)
	} else {
		// 2013 (order not queryable yet) and 3023 (processing) are transient: the order may not be
		// queryable immediately after provisioning.
		response.Status, response.ResultCode = provider.StatusPending, provider.ResultProcessing
		response.Message = inquireResp.ResponseHeader.ResponseDescription
		response.ErrorCode = inquireResp.ResponseHeader.ResponseCode
	}

	// success must reflect the actual payment outcome, not the inquiry envelope. Up to here
	// response.Success was the header responseCode==0, which only means the status query itself was
	// processed; a declined SALE (e.g. 4001 "Kart Limiti yetersiz") still arrives under a
	// "successful" inquiry header. Rebind success to the resolved payment status so callers never
	// see success=true on a failed/pending payment (critical for auto top-up: don't credit a
	// balance for a payment that was not actually collected).
	response.Success = response.Status == provider.StatusSuccessful

	return response, nil
}

// resultCodes are the answers with a meaning of their own; the shared contract names the rest.
var resultCodes = map[string]provider.ResultCode{
	responseCodeProcessing:        provider.ResultProcessing,
	responseCodeReverseAfterRecon: provider.ResultUseRefund,
	responseCodeNoLimit:           provider.ResultInsufficientFunds,
}

func resultCode(code string) provider.ResultCode {
	if provisionTimeoutCodes[code] {
		return provider.ResultUnknown
	}
	return resultCodes[code]
}

// applyProvisions reads the payment out of its provision list. The sale row is the payment; a
// reverse or a refund changes it only when it succeeded. RefundedAmount is what the refunds returned,
// and the shared contract decides whether that is all of it.
func (p *PaycellProvider) applyProvisions(list []PaycellProvisionListItem, response *provider.PaymentResponse) {
	var sale, reverse *PaycellProvisionListItem
	var refunded int64
	unreadable := false
	for i := range list {
		row := &list[i]
		switch row.ProvisionType {
		case "REVERSE":
			if row.ResponseCode == responseCodeSuccess {
				reverse = row
			}
		case "REFUND":
			if row.ResponseCode != responseCodeSuccess {
				continue
			}
			kurus, err := strconv.ParseInt(row.Amount, 10, 64)
			if err != nil {
				unreadable = true
				logger.Warn("paycell: refund amount cannot be read", logger.LogContext{
					Provider: "paycell",
					Fields:   map[string]any{"payment_id": response.PaymentID, "amount": row.Amount},
				})
				continue
			}
			refunded += kurus
		default:
			sale = row
		}
	}

	if sale != nil {
		response.Message = sale.ResponseDescription
		if kurus, err := strconv.ParseFloat(sale.Amount, 64); err == nil && sale.ResponseCode == responseCodeSuccess {
			response.Amount = kurus / 100
		}
	}
	switch {
	case reverse != nil:
		response.Status, response.Message = provider.StatusCancelled, reverse.ResponseDescription
	case unreadable:
		response.Status = provider.StatusRefunded // money went back, but not how much
	case refunded > 0:
		response.Status, response.RefundedAmount = provider.StatusSuccessful, float64(refunded)/100
	case sale == nil:
		response.Status = provider.StatusPending // no provision yet
	case sale.ResponseCode == responseCodeSuccess:
		response.Status = provider.StatusSuccessful
	case sale.ResponseCode == responseCodeProcessing:
		response.Status, response.ResultCode = provider.StatusPending, provider.ResultProcessing
	default:
		response.Status, response.ErrorCode = provider.StatusFailed, sale.ResponseCode
		response.ResultCode = resultCode(sale.ResponseCode)
	}
}

// inquireAll asks Paycell for the provision referenceNumber and everything done to it since, logged
// on p.logID.
func (p *PaycellProvider) inquireAll(ctx context.Context, originalReferenceNumber, msisdn string) (*PaycellInquireResponse, error) {
	// Set clientIP for inquire operation - use a default if not available
	if p.clientIP == "" {
		p.clientIP = "127.0.0.1" // Default fallback
	}

	// Prepare request according to PayCell documentation
	transactionID := p.generateTransactionID()
	transactionDateTime := p.generateTransactionDateTime()

	// Create request structure as shown in documentation
	paycellReq := map[string]any{
		"paymentMethodType":       "CREDIT_CARD",
		"merchantCode":            p.merchantID,
		"msisdn":                  msisdn,
		"originalReferenceNumber": originalReferenceNumber,
		"referenceNumber":         p.generateReferenceNumber(),
		"currency":                "TRY",
		"paymentType":             "SALE",
		"orderId":                 originalReferenceNumber,
		"requestHeader": PaycellRequestHeader{
			TransactionID:       transactionID,
			TransactionDateTime: transactionDateTime,
			ClientIPAddress:     p.clientIP,
			ApplicationName:     p.username,
			ApplicationPwd:      p.password,
		},
	}

	// Add provider request to client request log
	if reqMap, err := provider.StructToMap(paycellReq); err == nil {
		p.logRequest("providerInquireRequest", reqMap, p.logID)
	}

	// Use new HTTP client
	httpReq := &provider.HTTPRequest{
		Method:   "POST",
		Endpoint: endpointInquireAll,
		Body:     paycellReq,
	}

	resp, err := p.httpClient.SendJSON(ctx, httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to send inquire request: %w", err)
	}

	var inquireResp PaycellInquireResponse
	if err := p.httpClient.ParseJSONResponse(resp, &inquireResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal inquire response: %w. Response body: %s", err, resp.RawBody)
	}

	// Add provider request to client request log
	if reqMap, err := provider.StructToMap(inquireResp); err == nil {
		p.logRequest("providerInquireResponse", reqMap, p.logID)
	}

	return &inquireResp, nil
}

// RefundLedger reads what Paycell itself recorded as returned for a payment: the successful refunds
// in its provision list, and whether it was reversed. Anything Paycell has not settled (3023, a
// header error) is an error, because the guard must not decide on it.
func (p *PaycellProvider) RefundLedger(ctx context.Context, paymentID string, logID int64) (provider.RefundLedger, error) {
	p.logID = logID
	ref, err := p.logs().nested(paymentID, "providerProvisionRequest", "referenceNumber")
	if err != nil {
		return provider.RefundLedger{}, fmt.Errorf("failed to get reference number: %s %w", paymentID, err)
	}
	msisdn, err := p.logs().value(paymentID, "msisdn")
	if err != nil {
		return provider.RefundLedger{}, fmt.Errorf("failed to get msisdn: %s %w", paymentID, err)
	}

	resp, err := p.inquireAll(ctx, ref, msisdn)
	if err != nil {
		return provider.RefundLedger{}, err
	}
	if code := resp.ResponseHeader.ResponseCode; code != responseCodeSuccess {
		return provider.RefundLedger{}, fmt.Errorf("paycell inquire answered %s", code)
	}

	var ledger provider.RefundLedger
	for _, item := range resp.ProvisionList {
		if item.ProvisionType != "REFUND" && item.ProvisionType != "REVERSE" {
			continue
		}
		switch item.ResponseCode {
		case responseCodeSuccess:
		case responseCodeProcessing:
			return provider.RefundLedger{}, fmt.Errorf("paycell %s still processing", item.ProvisionType)
		default:
			continue // declined: nothing was returned
		}
		if item.ProvisionType == "REVERSE" {
			ledger.Reversed = true
			continue
		}
		kurus, err := strconv.ParseInt(item.Amount, 10, 64)
		if err != nil {
			return provider.RefundLedger{}, fmt.Errorf("paycell refund amount %q: %w", item.Amount, err)
		}
		ledger.RefundedMinor += kurus
	}
	return ledger, nil
}

// statusWithoutProvision answers for a payment whose log holds no provision. Complete3DPayment
// provisions only after threeDResult "0", so a logged rejection is final and no money moved. A
// 3D session without a result is pending: the payer may still be on the bank page, unless a failed
// callback for it reached provisioning, or no callback came and none can come any more (failed). A
// successful result without a provision stays an error, because logRequest drops write failures
// and the provision may have been sent unlogged. notFound is the provision lookup's error, returned
// unchanged when nothing at all is logged.
func (p *PaycellProvider) statusWithoutProvision(ctx context.Context, paymentID string, notFound error) (*provider.PaymentResponse, error) {
	now := time.Now()

	resultJSON, err := p.logs().object(paymentID, "getThreeDSessionResultResponse")
	switch {
	case err == nil:
		var result PaycellGetThreeDSessionResultResponse
		if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
			return nil, fmt.Errorf("failed to parse logged 3D result: %s %w", paymentID, err)
		}
		if result.ThreeDOperationResult.ThreeDResult == responseCodeSuccess {
			return nil, fmt.Errorf("3D result is successful but no provision is logged, outcome unknown: %s", paymentID)
		}
		return &provider.PaymentResponse{
			Success:          false,
			Status:           provider.StatusFailed,
			PaymentID:        paymentID,
			TransactionID:    result.ThreeDOperationResult.ResponseHeader.TransactionID,
			Currency:         "TRY",
			Message:          threeDFailureMessage(&result),
			ErrorCode:        result.ThreeDOperationResult.ThreeDResult,
			SystemTime:       &now,
			ProviderResponse: result,
		}, nil
	case !errors.Is(err, provider.ErrLogValueNotFound):
		return nil, fmt.Errorf("failed to get 3D result: %s %w", paymentID, err)
	}

	// The lookups above read the callback row too, so this is a guard: a callback that got a successful
	// 3D result or sent a provision may have moved money. A logged callback also rules out expiry below.
	callbackJSON, err := p.logs().callbackRequest(paymentID)
	callbackLogged := err == nil
	switch {
	case err == nil:
		var callback struct {
			Provision json.RawMessage                        `json:"providerProvisionRequest"`
			Result    *PaycellGetThreeDSessionResultResponse `json:"getThreeDSessionResultResponse"`
		}
		if err := json.Unmarshal([]byte(callbackJSON), &callback); err != nil {
			return nil, fmt.Errorf("failed to parse logged 3D callback: %s %w", paymentID, err)
		}
		provisioned := len(callback.Provision) > 0 && string(callback.Provision) != "null"
		authenticated := callback.Result != nil && callback.Result.ThreeDOperationResult.ThreeDResult == responseCodeSuccess
		if provisioned || authenticated {
			return nil, fmt.Errorf("3D callback reached provisioning but its outcome is not logged, outcome unknown: %s", paymentID)
		}
	case !errors.Is(err, provider.ErrLogValueNotFound):
		return nil, fmt.Errorf("failed to get 3D callback: %s %w", paymentID, err)
	}

	// merchantCode is in both getThreeDSession bodies (card token and saved card) and is not masked.
	if _, err := p.logs().nested(paymentID, "getThreeDSessionRequest", "merchantCode"); err != nil {
		if errors.Is(err, provider.ErrLogValueNotFound) {
			return nil, fmt.Errorf("failed to get reference number: %s %w", paymentID, notFound)
		}
		return nil, fmt.Errorf("failed to get 3D session: %s %w", paymentID, err)
	}

	// A logged callback without a result may still be running, so only a session no callback reached
	// can expire.
	if !callbackLogged {
		phase, err := p.logs().callbackPhase(ctx, paymentID)
		if err != nil {
			return nil, fmt.Errorf("failed to get 3D callback state: %s %w", paymentID, err)
		}
		switch phase {
		case provider.CallbackAccepted:
			// Its log row is missing (logRequest drops write failures), so it may have provisioned.
			return nil, fmt.Errorf("3D callback was accepted but is not logged, outcome unknown: %s", paymentID)
		case provider.CallbackClosed:
			return &provider.PaymentResponse{
				Success:    false,
				Status:     provider.StatusFailed,
				PaymentID:  paymentID,
				Currency:   "TRY",
				Message:    "3D session expired",
				ErrorCode:  errorCodeThreeDSessionExpired,
				ResultCode: provider.ResultSessionExpired,
				SystemTime: &now,
			}, nil
		}
	}

	return &provider.PaymentResponse{
		Success:    false,
		Status:     provider.StatusPending,
		PaymentID:  paymentID,
		Currency:   "TRY",
		Message:    "3D authentication not completed",
		SystemTime: &now,
	}, nil
}

// threeDFailureMessage is the message for a rejected 3D result: Paycell's mdErrorMessage (the
// bank's reason, e.g. a wrong 3D password) when present, otherwise the result's description.
func threeDFailureMessage(result *PaycellGetThreeDSessionResultResponse) string {
	if result.MdErrorMessage != "" {
		return result.MdErrorMessage
	}
	return result.ThreeDOperationResult.ThreeDResultDescription
}

// CancelPayment cancels a payment (reverse operation)
func (p *PaycellProvider) CancelPayment(ctx context.Context, request provider.CancelRequest) (*provider.PaymentResponse, error) {
	if request.PaymentID == "" {
		return nil, provider.NotSent(errors.New("paycell: paymentID is required"))
	}
	p.logID = request.LogID

	// reverse targets the provision by its referenceNumber, so both values have to come from
	// providerProvisionRequest and nowhere else. A recursive any-key lookup also matches the
	// referenceNumber that inquireAll generates for itself, which would reverse a different
	// order, and it finds several representations of "amount" (TRY with a decimal point next
	// to the kuruş value Paycell requires) with no defined winner. Missing keys must fail the
	// cancel rather than fall back to a guess: reversing the wrong transaction moves money.
	originalReferenceNumber, err := p.logs().nested(request.PaymentID, "providerProvisionRequest", "referenceNumber")
	if err != nil {
		return nil, provider.NotSent(fmt.Errorf("failed to get reference number: %s %w", request.PaymentID, err))
	}

	amountStr, err := p.logs().nested(request.PaymentID, "providerProvisionRequest", "amount")
	if err != nil {
		return nil, provider.NotSent(fmt.Errorf("failed to get amount: %s %w", request.PaymentID, err))
	}

	msisdn, err := p.logs().value(request.PaymentID, "msisdn")
	if err != nil {
		return nil, provider.NotSent(fmt.Errorf("failed to get phone number: %s %w", request.PaymentID, err))
	}
	p.phoneNumber = msisdn

	// Set clientIP for reverse operation - use a default if not available
	if p.clientIP == "" {
		p.clientIP = "127.0.0.1" // Default fallback
	}

	// Prepare request according to PayCell documentation
	transactionID := p.generateTransactionID()
	transactionDateTime := p.generateTransactionDateTime()

	// Create request structure as shown in documentation
	paycellReq := map[string]any{
		"merchantCode":            p.merchantID,
		"msisdn":                  p.phoneNumber,
		"originalReferenceNumber": originalReferenceNumber,
		"referenceNumber":         p.generateReferenceNumber(),
		"amount":                  amountStr,
		"requestHeader": map[string]any{
			"applicationName":     p.username,
			"applicationPwd":      p.password,
			"clientIPAddress":     p.clientIP,
			"transactionDateTime": transactionDateTime,
			"transactionId":       transactionID,
		},
	}

	// Add provider request to client request log
	if reqMap, err := provider.StructToMap(paycellReq); err == nil {
		p.logRequest("reverseRequest", reqMap, p.logID)
	}

	// Use new HTTP client
	httpReq := &provider.HTTPRequest{
		Method:   "POST",
		Endpoint: endpointReverse,
		Body:     paycellReq,
	}

	resp, err := p.httpClient.SendJSON(ctx, httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to send reverse request: %w", err)
	}

	var reverseResp PaycellReverseResponse
	if err := p.httpClient.ParseJSONResponse(resp, &reverseResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal reverse response: %w. Response body: %s", err, resp.RawBody)
	}

	now := time.Now()
	response := &provider.PaymentResponse{
		PaymentID:        request.PaymentID,
		TransactionID:    reverseResp.ResponseHeader.TransactionID,
		SystemTime:       &now,
		Currency:         "TRY",
		Message:          reverseResp.ResponseHeader.ResponseDescription,
		ProviderResponse: reverseResp,
	}
	switch code := reverseResp.ResponseHeader.ResponseCode; code {
	case responseCodeSuccess, responseCodeAlreadyReversed: // reversed now, or by an earlier cancel
		response.Success, response.Status = true, provider.StatusCancelled
	default:
		response.Status, response.ErrorCode, response.ResultCode = provider.StatusFailed, code, resultCode(code)
	}

	return response, nil
}

// RefundPayment refunds a payment
func (p *PaycellProvider) RefundPayment(ctx context.Context, request provider.RefundRequest) (*provider.RefundResponse, error) {
	if request.PaymentID == "" {
		return nil, provider.NotSent(errors.New("paycell: paymentID is required"))
	}

	if request.RefundAmount <= 0 {
		return nil, provider.NotSent(errors.New("paycell: refund amount must be greater than 0"))
	}
	p.logID = request.LogID

	// refundAll targets the provision by its referenceNumber. Same reasoning as CancelPayment:
	// the recursive lookup can return inquireAll's own referenceNumber and refund a different
	// order. The amount below is not affected, it comes from the caller's request.
	originalReferenceNumber, err := p.logs().nested(request.PaymentID, "providerProvisionRequest", "referenceNumber")
	if err != nil {
		return nil, provider.NotSent(fmt.Errorf("failed to get reference number: %s %w", request.PaymentID, err))
	}

	msisdn, err := p.logs().value(request.PaymentID, "msisdn")
	if err != nil {
		return nil, provider.NotSent(fmt.Errorf("failed to get phone number: %s %w", request.PaymentID, err))
	}
	p.phoneNumber = msisdn

	// Set clientIP for refund operation - use a default if not available
	if p.clientIP == "" {
		p.clientIP = "127.0.0.1" // Default fallback
	}

	// Prepare request according to PayCell documentation
	transactionID := p.generateTransactionID()
	transactionDateTime := p.generateTransactionDateTime()

	// The same conversion the refund guard records, so its ledger comparison matches what was sent.
	amountInKurus := strconv.FormatInt(provider.MinorUnits(request.RefundAmount), 10)

	// Create request structure as shown in documentation
	paycellReq := map[string]any{
		"msisdn":                  p.phoneNumber,
		"merchantCode":            p.merchantID,
		"originalReferenceNumber": originalReferenceNumber,
		"referenceNumber":         p.generateReferenceNumber(),
		"amount":                  amountInKurus,
		"pointAmount":             "", // Empty as shown in example
		"requestHeader": map[string]any{
			"applicationName":     p.username,
			"applicationPwd":      p.password,
			"clientIPAddress":     p.clientIP,
			"transactionDateTime": transactionDateTime,
			"transactionId":       transactionID,
		},
	}

	// Add provider request to client request log
	if reqMap, err := provider.StructToMap(paycellReq); err == nil {
		p.logRequest("refundRequest", reqMap, p.logID)
	}

	// Use new HTTP client
	httpReq := &provider.HTTPRequest{
		Method:   "POST",
		Endpoint: endpointRefundAll,
		Body:     paycellReq,
	}

	resp, err := p.httpClient.SendJSON(ctx, httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to send refund request: %w", err)
	}

	var refundResp PaycellReverseResponse // Using same response structure as reverse
	if err := p.httpClient.ParseJSONResponse(resp, &refundResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal refund response: %w. Response body: %s", err, resp.RawBody)
	}

	// Convert to standard refund response
	now := time.Now()
	response := &provider.RefundResponse{
		Success:      refundResp.ResponseHeader.ResponseCode == "0",
		RefundID:     refundResp.ResponseHeader.TransactionID,
		PaymentID:    request.PaymentID,
		RefundAmount: request.RefundAmount,
		Status:       "refunded",
		Message:      refundResp.ResponseHeader.ResponseDescription,
		SystemTime:   &now,
		RawResponse:  refundResp,
	}

	// Set status and error code based on refund result
	if refundResp.ResponseHeader.ResponseCode != "0" {
		response.Success = false
		response.Status = "failed"
		response.ErrorCode = refundResp.ResponseHeader.ResponseCode
		response.ResultCode = resultCode(refundResp.ResponseHeader.ResponseCode)
	}

	return response, nil
}

// ValidateWebhook validates Paycell webhook data
func (p *PaycellProvider) ValidateWebhook(ctx context.Context, data, headers map[string]string) (bool, map[string]string, error) {
	// Paycell doesn't have webhook validation in the same way
	// This is more for completion callbacks
	return true, data, nil
}

func (p *PaycellProvider) GetCommission(ctx context.Context, request provider.CommissionRequest) (provider.CommissionResponse, error) {
	// Prepare request header
	transactionID := p.generateTransactionID()
	transactionDateTime := p.generateTransactionDateTime()

	if p.clientIP == "" {
		p.clientIP = "127.0.0.1"
	}

	commissionReq := map[string]any{
		"binValue":         request.BinValue,
		"installmentCount": strconv.Itoa(request.InstallmentCount),
		"merchantCode":     p.merchantID,
		"amount":           provider.MinorUnits(request.Amount),
		"requestHeader": PaycellRequestHeader{
			ApplicationName:     p.username,
			ApplicationPwd:      p.password,
			ClientIPAddress:     p.clientIP,
			TransactionDateTime: transactionDateTime,
			TransactionID:       transactionID,
		},
	}

	// Use new HTTP client
	httpReq := &provider.HTTPRequest{
		Method:   "POST",
		Endpoint: endpointGetPrepaidCommission,
		Body:     commissionReq,
	}

	resp, err := p.httpClient.SendJSON(ctx, httpReq)
	if err != nil {
		return provider.CommissionResponse{}, err
	}

	// Parse response
	var paycellResp struct {
		CommissionAmount string                `json:"commissionAmount"`
		CommissionRate   string                `json:"commissionRate"`
		GrossAmount      string                `json:"grossAmount"`
		NetAmount        string                `json:"netAmount"`
		ResponseHeader   PaycellResponseHeader `json:"responseHeader"`
	}
	if err := p.httpClient.ParseJSONResponse(resp, &paycellResp); err != nil {
		return provider.CommissionResponse{}, err
	}

	// Map to provider.CommissionResponse
	commissionAmount, _ := strconv.ParseFloat(paycellResp.CommissionAmount, 64)
	commissionRate, _ := strconv.ParseFloat(paycellResp.CommissionRate, 64)
	grossAmount, _ := strconv.ParseFloat(paycellResp.GrossAmount, 64)
	netAmount, _ := strconv.ParseFloat(paycellResp.NetAmount, 64)

	respCode := paycellResp.ResponseHeader.ResponseCode
	respDesc := paycellResp.ResponseHeader.ResponseDescription

	return provider.CommissionResponse{
		Success:          respCode == "0",
		Message:          respDesc,
		NetAmount:        netAmount,
		GrossAmount:      grossAmount,
		CommissionRate:   commissionRate,
		CommissionAmount: commissionAmount,
	}, nil
}

func (p *PaycellProvider) threeDSessionResult(ctx context.Context, callbackState *provider.CallbackState) (*PaycellGetThreeDSessionResultResponse, error) {
	paymentID := callbackState.PaymentID
	if paymentID == "" {
		return nil, errors.New("paycell: paymentID is required")
	}

	// Prepare request according to PayCell documentation
	transactionID := p.generateTransactionID()
	transactionDateTime := p.generateTransactionDateTime()

	// Create request structure as shown in documentation
	paycellReq := map[string]any{
		"merchantCode":    p.merchantID,
		"msisdn":          p.phoneNumber,
		"threeDSessionId": callbackState.PaymentID,
		"requestHeader": PaycellRequestHeader{
			TransactionID:       transactionID,
			TransactionDateTime: transactionDateTime,
			ClientIPAddress:     callbackState.ClientIP,
			ApplicationName:     p.username,
			ApplicationPwd:      p.password,
		},
	}

	// Add provider request to client request log
	if reqMap, err := provider.StructToMap(paycellReq); err == nil {
		p.logRequest("getThreeDSessionResultRequest", reqMap, p.logID)
	}

	// Use new HTTP client
	httpReq := &provider.HTTPRequest{
		Method:   "POST",
		Endpoint: endpointGetThreeDSessionResult,
		Body:     paycellReq,
	}

	resp, err := p.httpClient.SendJSON(ctx, httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to send getThreeDSessionResult request: %w", err)
	}

	var threeDSessionResp PaycellGetThreeDSessionResultResponse
	if err := p.httpClient.ParseJSONResponse(resp, &threeDSessionResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal getThreeDSessionResult response: %w. Response body: %s", err, resp.RawBody)
	}

	if reqMap, err := provider.StructToMap(threeDSessionResp); err == nil {
		p.logRequest("getThreeDSessionResultResponse", reqMap, p.logID)
	}

	return &threeDSessionResp, nil
}

// validatePaymentRequest validates payment request parameters
func (p *PaycellProvider) validatePaymentRequest(request provider.PaymentRequest, is3D bool) error {
	if request.TenantID == 0 {
		return errors.New("tenantID is required")
	}

	if request.Amount <= 0 {
		return errors.New("amount must be greater than 0")
	}

	if request.Currency == "" {
		return errors.New("currency is required")
	}

	if request.Customer.PhoneNumber == "" {
		return errors.New("customer phone number is required")
	}

	if len(provider.NormalizeMSISDN(request.Customer.PhoneNumber)) != 10 {
		return errors.New("phone number must be 10 digits")
	}

	if request.CardInfo.CardNumber == "" {
		return errors.New("card number is required")
	}

	if request.CardInfo.ExpireMonth == "" || request.CardInfo.ExpireYear == "" {
		return errors.New("card expiry date is required")
	}

	if request.CardInfo.CVV == "" {
		return errors.New("card CVV is required")
	}

	if is3D && request.CallbackURL == "" {
		return errors.New("callback URL is required for 3D payments")
	}

	return nil
}

// processPayment handles the main payment processing logic
func (p *PaycellProvider) processPayment(ctx context.Context, request provider.PaymentRequest, is3D bool) (*provider.PaymentResponse, error) {
	request.Customer.PhoneNumber = provider.NormalizeMSISDN(request.Customer.PhoneNumber)
	p.phoneNumber = request.Customer.PhoneNumber
	// Step 1: Get card token from getCardTokenSecure service
	cardToken, err := p.getCardTokenSecure(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("failed to get card token: %w", err)
	}

	// Step 2: Process payment based on 3D requirement
	if is3D {
		return p.provision3D(ctx, request, cardToken)
	}

	return p.provisionAll(ctx, request, cardToken, "")
}

// getCardTokenSecure handles card tokenization according to Paycell docs
func (p *PaycellProvider) getCardTokenSecure(ctx context.Context, request provider.PaymentRequest) (string, error) {
	// Generate transaction details using docs-compliant format
	transactionDateTime := p.generateTransactionDateTime()
	transactionID := testPrefix + transactionDateTime

	// Get a card token from card details (card tokenization only)
	cardTokenRequest := PaycellGetCardTokenSecureRequest{
		Header: PaycellRequestHeader{
			ApplicationName:     p.username,
			ApplicationPwd:      p.password,
			TransactionDateTime: transactionDateTime,
			TransactionID:       transactionID,
		},
		CCAuthor:        request.CardInfo.CardHolderName,
		CreditCardNo:    request.CardInfo.CardNumber,
		ExpireDateMonth: request.CardInfo.ExpireMonth,
		ExpireDateYear:  getLastTwoDigits(request.CardInfo.ExpireYear),
		CvcCode:         request.CardInfo.CVV,
		HashData:        p.generateHashData(transactionID, transactionDateTime),
	}

	// add provider request to client request

	if reqMap, err := provider.StructToMap(cardTokenRequest); err == nil {
		p.logRequest("cardTokenRequest", reqMap, p.logID)
	}

	// Use new HTTP client
	httpReq := &provider.HTTPRequest{
		Method:   "POST",
		Endpoint: endpointGetCardTokenSecure,
		Body:     cardTokenRequest,
	}

	resp, err := p.paymentManagementClient.SendJSON(ctx, httpReq)
	if err != nil {
		return "", fmt.Errorf("failed to send card token request: %w", err)
	}

	var cardTokenResp PaycellGetCardTokenSecureResponse
	if err := p.paymentManagementClient.ParseJSONResponse(resp, &cardTokenResp); err != nil {
		return "", fmt.Errorf("failed to unmarshal card token response: %w. Response body: %s", err, resp.RawBody)
	}

	// Check for success
	if cardTokenResp.Header.ResponseCode != "0" {
		return "", fmt.Errorf("card token error: %s - %s", cardTokenResp.Header.ResponseCode, cardTokenResp.Header.ResponseDescription)
	}

	// add provider response to client request
	if respMap, err := provider.StructToMap(cardTokenResp); err == nil {
		p.logRequest("cardTokenResponse", respMap, p.logID)
	}

	// Return the card token
	return cardTokenResp.CardToken, nil
}

// generateHashData generates hash data for requests using test constants
func (p *PaycellProvider) generateHashData(transactionID, transactionDateTime string) string {
	// Stage 1: SecurityData = hash(applicationPwd + applicationName)
	securityDataInput := p.password + p.username
	securityData := p.generateHash(securityDataInput)

	// Stage 2: HashData = hash(applicationName + transactionId + transactionDateTime + secureCode + securityData)
	hashDataInput := p.username + transactionID + transactionDateTime + p.secureCode + securityData
	return p.generateHash(hashDataInput)
}

// generateHash generates hash using Paycell's algorithm
func (p *PaycellProvider) generateHash(data string) string {
	// Convert to uppercase, then SHA-256, then base64
	upperData := strings.ToUpper(data)
	hasher := sha256.New()
	hasher.Write([]byte(upperData))
	hashBytes := hasher.Sum(nil)
	return base64.StdEncoding.EncodeToString(hashBytes)
}

// provisionWithToken processes a regular payment with card token
func (p *PaycellProvider) provisionAll(ctx context.Context, request provider.PaymentRequest, cardToken string, threeDSessionID string) (*provider.PaymentResponse, error) {
	transactionID := p.generateTransactionID()
	transactionDateTime := p.generateTransactionDateTime()

	requestHeader := PaycellRequestHeader{
		ApplicationName:     p.username,
		ApplicationPwd:      p.password,
		ClientIPAddress:     p.clientIP,
		TransactionDateTime: transactionDateTime,
		TransactionID:       transactionID,
	}

	// Convert amount to kuruş (multiply by 100)
	amountInKurus := strconv.FormatFloat(request.Amount*100, 'f', 0, 64)

	referenceNumber := p.generateReferenceNumber()
	/* paycellReq := PaycellProvisionRequest{
		ExtraParameters:   nil,
		RequestHeader:     requestHeader,
		Amount:            amountInKurus,
		CardToken:         cardToken,
		Currency:          request.Currency,
		InstallmentCount:  request.InstallmentCount,
		MerchantCode:      p.merchantID,
		MSISDN:            request.Customer.PhoneNumber,
		PaymentType:       "SALE",
		PaymentMethodType: "CREDIT_CARD",
		ReferenceNumber:   referenceNumber,
		ThreeDSessionID:   threeDSessionID,
	} */

	paycellReq := map[string]any{
		"requestHeader":     requestHeader,
		"amount":            amountInKurus,
		"cardToken":         cardToken,
		"currency":          request.Currency,
		"installmentCount":  request.InstallmentCount,
		"merchantCode":      p.merchantID,
		"msisdn":            request.Customer.PhoneNumber,
		"paymentType":       "SALE",
		"paymentMethodType": "CREDIT_CARD",
		"referenceNumber":   referenceNumber,
		"threeDSessionId":   threeDSessionID,
	}

	// add provider request to client request
	if reqMap, err := provider.StructToMap(paycellReq); err == nil {
		p.logRequest("providerProvisionRequest", reqMap, p.logID)
	}

	// Use new HTTP client
	httpReq := &provider.HTTPRequest{
		Method:   "POST",
		Endpoint: endpointProvisionAll,
		Body:     paycellReq,
	}

	// From here on the outcome may be unknown rather than failed: the money can be captured at
	// Paycell while this call reports an error. compensation.go resolves those; the error the
	// caller gets is unchanged.
	resp, err := p.httpClient.SendJSON(ctx, httpReq)
	if err != nil {
		p.scheduleProvisionCompensation(newUnknownProvision(paycellReq, p.logID, p.clientIP, "send_error"))
		return nil, fmt.Errorf("failed to send request: %w", err)
	}

	var paycellResp PaycellProvisionResponse
	if err := p.httpClient.ParseJSONResponse(resp, &paycellResp); err != nil {
		p.scheduleProvisionCompensation(newUnknownProvision(paycellReq, p.logID, p.clientIP, "parse_error"))
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	if provisionTimeoutCodes[paycellResp.ResponseHeader.ResponseCode] {
		p.scheduleProvisionCompensation(newUnknownProvision(paycellReq, p.logID, p.clientIP, "timeout_code_"+paycellResp.ResponseHeader.ResponseCode))
	}

	// add provider request to client request
	if reqMap, err := provider.StructToMap(paycellResp); err == nil {
		p.logRequest("providerProvisionResponse", reqMap, p.logID)
	}

	success := paycellResp.ResponseHeader.ResponseCode == responseCodeSuccess
	status := provider.StatusFailed
	if success {
		status = provider.StatusSuccessful
	}

	// Amount and Currency come from the request: provisionAll's response does not echo them, and
	// without them a non-3D payment answered with amount 0. The saved-card path
	// (provisionAllWithCardId) has always done this; the two now agree.
	now := time.Now()
	return &provider.PaymentResponse{
		Success:          success,
		Status:           status,
		PaymentID:        paycellResp.ResponseHeader.TransactionID,
		TransactionID:    paycellResp.ResponseHeader.TransactionID,
		Amount:           request.Amount,
		Currency:         request.Currency,
		Message:          paycellResp.ResponseHeader.ResponseDescription,
		ErrorCode:        paycellResp.ResponseHeader.ResponseCode,
		ResultCode:       resultCode(paycellResp.ResponseHeader.ResponseCode),
		SystemTime:       &now,
		ProviderResponse: paycellResp,
	}, nil
}

// provision3DWithToken processes a 3D secure payment with card token
func (p *PaycellProvider) provision3D(ctx context.Context, request provider.PaymentRequest, cardToken string) (*provider.PaymentResponse, error) {
	// First, get 3D session
	threeDSession, err := p.getThreeDSession(ctx, request, cardToken)
	if err != nil {
		return nil, fmt.Errorf("failed to get 3D session: %w", err)
	}

	// Callback state stored server-side; the callback URL carries only its id
	state := provider.CallbackState{
		TenantID:         int(request.TenantID),
		PaymentID:        threeDSession.ThreeDSessionId,
		OriginalCallback: request.CallbackURL,
		Amount:           request.Amount,
		Currency:         request.Currency,
		LogID:            p.logID,
		Provider:         "paycell",
		Environment:      request.Environment,
		Timestamp:        time.Now(),
		ClientIP:         request.ClientIP,
		Installment:      request.InstallmentCount,
		SessionID:        request.SessionID,
	}

	// Use short callback URL system with database storage
	gopayCallbackURL, err := provider.CreateShortCallbackURL(ctx, p.gopayBaseURL, "paycell", state)
	if err != nil {
		return nil, fmt.Errorf("failed to create short callback URL: %w", err)
	}
	success := threeDSession.ResponseHeader.ResponseCode == "0"
	var status provider.PaymentStatus
	if success {
		status = provider.StatusSuccessful
	} else {
		status = provider.StatusFailed
	}

	now := time.Now()
	// Return only redirect URL (like other providers)
	return &provider.PaymentResponse{
		Success:          success,
		Status:           status,
		PaymentID:        threeDSession.ThreeDSessionId,
		TransactionID:    threeDSession.ResponseHeader.TransactionID,
		Amount:           request.Amount,
		Currency:         request.Currency,
		HTML:             p.generate3DSecureHTML(threeDSession.ThreeDSessionId, gopayCallbackURL),
		Message:          threeDSession.ResponseHeader.ResponseDescription,
		SystemTime:       &now,
		ProviderResponse: threeDSession,
	}, nil
}

// getThreeDSession gets 3D session for secure payment
func (p *PaycellProvider) getThreeDSession(ctx context.Context, request provider.PaymentRequest, cardToken string) (*PaycellGetThreeDSessionResponse, error) {
	endpoint := endpointGetThreeDSession
	transactionID := p.generateTransactionID()
	transactionDateTime := p.generateTransactionDateTime()

	paycellReq := PaycellGetThreeDSessionRequest{
		RequestHeader: PaycellRequestHeader{
			ApplicationName:     p.username,
			ApplicationPwd:      p.password,
			ClientIPAddress:     p.clientIP,
			TransactionDateTime: transactionDateTime,
			TransactionID:       transactionID,
		},
		MerchantCode:     p.merchantID,
		Msisdn:           request.Customer.PhoneNumber,
		Amount:           fmt.Sprintf("%.0f", request.Amount*100), // Convert to kuruş
		InstallmentCount: request.InstallmentCount,
		CardToken:        cardToken,
		TransactionType:  "AUTH",
		Target:           "MERCHANT",
	}

	// add provider request to client request
	if reqMap, err := provider.StructToMap(paycellReq); err == nil {
		p.logRequest("getThreeDSessionRequest", reqMap, p.logID)
	}

	// Use new HTTP client
	httpReq := &provider.HTTPRequest{
		Method:   "POST",
		Endpoint: endpoint,
		Body:     paycellReq,
	}

	resp, err := p.httpClient.SendJSON(ctx, httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to send getThreeDSession request: %w", err)
	}

	var threeDSessionResp PaycellGetThreeDSessionResponse
	if err := p.httpClient.ParseJSONResponse(resp, &threeDSessionResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal getThreeDSession response: %w. Response body: %s", err, resp.RawBody)
	}

	// Check for success
	if threeDSessionResp.ResponseHeader.ResponseCode != "0" {
		return nil, fmt.Errorf("getThreeDSession error: %s - %s", threeDSessionResp.ResponseHeader.ResponseCode, threeDSessionResp.ResponseHeader.ResponseDescription)
	}

	return &threeDSessionResp, nil
}

// generate3DSecureHTML generates HTML form for 3D secure authentication according to Paycell docs
func (p *PaycellProvider) generate3DSecureHTML(threeDSessionID, callbackURL string) string {
	// Determine the correct 3D secure URL based on environment
	threeDSecureURL := p.paymentManagementURL + endpointThreeDSecure

	html := fmt.Sprintf(`<!DOCTYPE html><html><head><title>3D Secure Authentication</title><meta charset="utf-8"></head><body><div style="text-align: center; margin-top: 50px;"><p>Ödeme işleminiz 3D güvenlik sayfasına yönlendiriliyor...</p><p>Payment is being redirected to 3D secure page...</p></div><form name="threeDForm" action="%s" method="POST"><input type="hidden" name="threeDSessionId" value="%s"><input type="hidden" name="callbackurl" value="%s"></form><script type="text/javascript">document.threeDForm.submit();</script></body></html>`, threeDSecureURL, threeDSessionID, callbackURL)

	return html
}

// generateTransactionID creates a 20-digit transaction ID
func (p *PaycellProvider) generateTransactionID() string {
	now := time.Now()
	return fmt.Sprintf("%010d%010d", now.Unix()%10000000000, now.Nanosecond()%10000000000)
}

// generateTransactionDateTime creates transaction datetime in Paycell format (YYYYMMddHHmmssSSS - 17 chars)
func (p *PaycellProvider) generateTransactionDateTime() string {
	now := time.Now()
	return now.Format("20060102150405") + fmt.Sprintf("%03d", now.Nanosecond()/1000000)
}

// generateReferenceNumber creates a unique reference number
func (p *PaycellProvider) generateReferenceNumber() string {
	now := time.Now()
	// Generate 20-digit numeric reference number
	// Use Unix timestamp (10 digits) + nanoseconds (6 digits) + crypto random (4 digits)
	timestamp := max(now.Unix(), 0)

	nanos := max(now.Nanosecond()/1000, 0) // Get microseconds (6 digits)

	// Generate 4-digit random number using crypto/rand
	randomBytes := make([]byte, 2)
	_, _ = rand.Read(randomBytes)
	random := int64(randomBytes[0])<<8 | int64(randomBytes[1])
	random = max(random%10000, 0) // Ensure it's 4 digits and non-negative

	// Combine to create 20-digit number, ensuring no overflow
	// Use uint64 to avoid negative values
	reference := uint64(timestamp)*100000000000000 + uint64(nanos)*10000 + uint64(random)

	return fmt.Sprintf("%020d", reference)
}

// generatePaycellHash generates hash for Paycell API authentication
func (p *PaycellProvider) generatePaycellHash(transactionID, transactionDateTime, secureCode string) string {
	// İlk aşama: SecurityData = hash(applicationPwd + applicationName)
	// Her parametre büyük harfe dönüştürülür
	securityDataInput := strings.ToUpper(p.password + p.username)
	securityDataHash := p.paycellHash(securityDataInput)
	securityDataUpper := strings.ToUpper(securityDataHash)

	// İkinci aşama: HashData = hash(applicationName + transactionId + transactionDateTime + secureCode + securityData)
	// Tüm parametreler büyük harfe dönüştürülür
	hashDataInput := strings.ToUpper(p.username+transactionID+transactionDateTime+secureCode) + securityDataUpper
	return p.paycellHash(hashDataInput)
}

// paycellHash generates SHA-256 hash and converts to base64 (no uppercase conversion here)
func (p *PaycellProvider) paycellHash(data string) string {
	hash := sha256.Sum256([]byte(data))
	encoded := base64.StdEncoding.EncodeToString(hash[:])
	return encoded
}

// getLastTwoDigits extracts last two digits from year
func getLastTwoDigits(year string) string {
	if len(year) >= 2 {
		return year[len(year)-2:]
	}
	return year
}

// generateSignature generates MD5 signature (for backward compatibility)
func (p *PaycellProvider) generateSignature(data string) string {
	// Simple hash for testing
	hash := sha256.Sum256([]byte(data))
	return fmt.Sprintf("%x", hash)
}

// PaycellRequestHeader represents the common request header for Paycell API
type PaycellRequestHeader struct {
	ApplicationName     string `json:"applicationName"`
	ApplicationPwd      string `json:"applicationPwd"`
	ClientIPAddress     string `json:"clientIPAddress"`
	TransactionDateTime string `json:"transactionDateTime"`
	TransactionID       string `json:"transactionId"`
}

type PaycellResponseHeader struct {
	TransactionID       string `json:"transactionId"`
	ResponseDateTime    string `json:"responseDateTime"`
	ResponseCode        string `json:"responseCode"`
	ResponseDescription string `json:"responseDescription"`
}

// PaycellGetCardTokenSecureRequest represents getCardTokenSecure request
type PaycellGetCardTokenSecureRequest struct {
	Header          PaycellRequestHeader `json:"header"`
	CCAuthor        string               `json:"ccAuthor"`
	CreditCardNo    string               `json:"creditCardNo"`
	ExpireDateMonth string               `json:"expireDateMonth"`
	ExpireDateYear  string               `json:"expireDateYear"`
	CvcCode         string               `json:"cvcNo"`
	HashData        string               `json:"hashData"`
}

// PaycellGetCardTokenSecureResponse represents getCardTokenSecure response
type PaycellGetCardTokenSecureResponse struct {
	Header    PaycellResponseHeader `json:"header"`
	CardToken string                `json:"cardToken"`
	HashData  string                `json:"hashData"`
}

// PaycellProvisionRequest represents provision request according to official docs
type PaycellProvisionRequest struct {
	ExtraParameters         map[string]any       `json:"extraParameters"`
	RequestHeader           PaycellRequestHeader `json:"requestHeader"`
	AcquirerBankCode        string               `json:"acquirerBankCode"`
	Amount                  string               `json:"amount"`
	CardID                  string               `json:"cardId"`
	CardToken               string               `json:"cardToken"`
	Currency                string               `json:"currency"`
	InstallmentCount        int                  `json:"installmentCount"`
	MerchantCode            string               `json:"merchantCode"`
	MSISDN                  string               `json:"msisdn"`
	OriginalReferenceNumber string               `json:"originalReferenceNumber"`
	PaymentType             string               `json:"paymentType"`
	PaymentMethodType       string               `json:"paymentMethodType"`
	Pin                     string               `json:"pin"`
	PointAmount             string               `json:"pointAmount"`
	ReferenceNumber         string               `json:"referenceNumber"`
	ThreeDSessionID         string               `json:"threeDSessionId"`
}

// PaycellProvisionResponse represents provision response
type PaycellProvisionResponse struct {
	ResponseHeader     PaycellResponseHeader `json:"responseHeader"`
	ExtraParameters    map[string]any        `json:"extraParameters"`
	AcquirerBankCode   string                `json:"acquirerBankCode"`
	IssuerBankCode     string                `json:"issuerBankCode"`
	ApprovalCode       string                `json:"approvalCode"`
	ReconciliationDate string                `json:"reconciliationDate"`
	Amount             string                `json:"amount"`
}

// PaycellGetThreeDSessionRequest represents getThreeDSession request matching docs format
type PaycellGetThreeDSessionRequest struct {
	RequestHeader    PaycellRequestHeader `json:"requestHeader"`
	Amount           string               `json:"amount"` // Amount in kuruş as string
	CardToken        string               `json:"cardToken"`
	InstallmentCount int                  `json:"installmentCount"`
	MerchantCode     string               `json:"merchantCode"`
	Msisdn           string               `json:"msisdn"`
	Target           string               `json:"target"`
	TransactionType  string               `json:"transactionType"`
}

// PaycellGetThreeDSessionResponse represents getThreeDSession response matching docs format
type PaycellGetThreeDSessionResponse struct {
	ResponseHeader  PaycellResponseHeader `json:"responseHeader"`
	ExtraParameters map[string]any        `json:"extraParameters"`
	ThreeDSessionId string                `json:"threeDSessionId"`
}

// PaycellGetThreeDSessionResultRequest represents getThreeDSessionResult request
type PaycellGetThreeDSessionResultRequest struct {
	RequestHeader   PaycellRequestHeader `json:"requestHeader"`
	MerchantCode    string               `json:"merchantCode"`
	ThreeDSessionID string               `json:"threeDSessionId"`
	MSISDN          string               `json:"msisdn"`
}

// PaycellInquireRequest represents inquire request
type PaycellInquireRequest struct {
	RequestHeader           PaycellRequestHeader `json:"requestHeader"`
	OriginalReferenceNumber string               `json:"originalReferenceNumber"`
	ReferenceNumber         string               `json:"referenceNumber"`
	MerchantCode            string               `json:"merchantCode"`
	MSISDN                  string               `json:"msisdn"`
	PaymentMethodType       string               `json:"paymentMethodType"`
}

// PaycellReverseRequest represents reverse request
type PaycellReverseRequest struct {
	RequestHeader           PaycellRequestHeader `json:"requestHeader"`
	OriginalReferenceNumber string               `json:"originalReferenceNumber"`
	ReferenceNumber         string               `json:"referenceNumber"`
	MerchantCode            string               `json:"merchantCode"`
	PaymentType             string               `json:"paymentType"`
}

// PaycellRefundRequest represents refund request
type PaycellRefundRequest struct {
	RequestHeader           PaycellRequestHeader `json:"requestHeader"`
	OriginalReferenceNumber string               `json:"originalReferenceNumber"`
	ReferenceNumber         string               `json:"referenceNumber"`
	MerchantCode            string               `json:"merchantCode"`
	Amount                  string               `json:"amount"`
	PaymentType             string               `json:"paymentType"`
}

// PaycellResponse represents a response from Paycell API (for backward compatibility)
type PaycellResponse struct {
	// Standard fields (backward compatibility)
	Success           bool   `json:"success"`
	Status            string `json:"status"`
	OrderID           string `json:"orderId"`
	PaymentID         string `json:"paymentId"`
	TransactionID     string `json:"transactionId"`
	Amount            string `json:"amount"`
	Currency          string `json:"currency"`
	Message           string `json:"message"`
	ErrorCode         string `json:"errorCode"`
	ErrorMessage      string `json:"errorMessage"`
	RedirectURL       string `json:"redirectUrl,omitempty"`
	HTML              string `json:"html,omitempty"`
	ThreeDSessionID   string `json:"threeDSessionId,omitempty"`
	ThreeDURL         string `json:"threeDUrl,omitempty"`
	ProvisionResponse string `json:"provisionResponse,omitempty"`
	ResponseCode      string `json:"responseCode"`
	ResponseMessage   string `json:"responseMessage"`

	// Real Paycell API response structure (for different endpoints)
	ResponseHeader PaycellResponseHeader `json:"responseHeader"`

	// Alternative header format (getCardTokenSecure uses this)
	Header PaycellResponseHeader `json:"header"`

	ExtraParameters         map[string]any `json:"extraParameters,omitempty"`
	AcquirerBankCode        string         `json:"acquirerBankCode,omitempty"`
	IssuerBankCode          string         `json:"issuerBankCode,omitempty"`
	ApprovalCode            string         `json:"approvalCode,omitempty"`
	ReconciliationDate      string         `json:"reconciliationDate,omitempty"`
	IyzPaymentID            string         `json:"iyzPaymentId,omitempty"`
	IyzPaymentTransactionID string         `json:"iyzPaymentTransactionId,omitempty"`
}

// PaycellGetThreeDSessionResultResponse represents the response from getThreeDSessionResult endpoint
type PaycellGetThreeDSessionResultResponse struct {
	ExtraParameters       any                          `json:"extraParameters"`
	CurrentStep           string                       `json:"currentStep"`
	MdErrorMessage        string                       `json:"mdErrorMessage"`
	MdStatus              string                       `json:"mdStatus"`
	ThreeDOperationResult PaycellThreeDOperationResult `json:"threeDOperationResult"`
}

// PaycellThreeDOperationResult represents the 3D operation result within getThreeDSessionResult response
type PaycellThreeDOperationResult struct {
	ThreeDResult            string                `json:"threeDResult"`
	ThreeDResultDescription string                `json:"threeDResultDescription"`
	ResponseHeader          PaycellResponseHeader `json:"responseHeader"`
}

// PaycellReverseResponse represents the response from reverse endpoint
type PaycellReverseResponse struct {
	ReconciliationDate     string                `json:"reconciliationDate"`
	ApprovalCode           string                `json:"approvalCode"`
	RetryStatusCode        *string               `json:"retryStatusCode"`
	RetryStatusDescription *string               `json:"retryStatusDescription"`
	ResponseHeader         PaycellResponseHeader `json:"responseHeader"`
}

// PaycellInquireResponse represents the response from inquireAll endpoint
type PaycellInquireResponse struct {
	ExtraParameters   any                        `json:"extraParameters"`
	OrderID           string                     `json:"orderId"`
	AcquirerBankCode  string                     `json:"acquirerBankCode"`
	Status            string                     `json:"status"`
	PaymentMethodType string                     `json:"paymentMethodType"`
	ProvisionList     []PaycellProvisionListItem `json:"provisionList"`
	ResponseHeader    PaycellResponseHeader      `json:"responseHeader"`
}

// PaycellProvisionListItem represents an item in the provision list
type PaycellProvisionListItem struct {
	ProvisionType       string `json:"provisionType"`
	TransactionID       string `json:"transactionId"`
	Amount              string `json:"amount"`
	ApprovalCode        string `json:"approvalCode"`
	DateTime            string `json:"dateTime"`
	ReconciliationDate  string `json:"reconciliationDate"`
	ResponseCode        string `json:"responseCode"`
	ResponseDescription string `json:"responseDescription"`
}
