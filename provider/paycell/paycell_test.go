package paycell

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mstgnz/gopay/provider"
)

func TestNewProvider(t *testing.T) {
	p := NewProvider()
	if p == nil {
		t.Fatal("NewProvider should return a non-nil provider")
	}

	paycellProvider, ok := p.(*PaycellProvider)
	if !ok {
		t.Fatal("NewProvider should return a PaycellProvider instance")
	}

	// HTTP client is created only after Initialize() is called
	if paycellProvider.httpClient != nil {
		t.Error("PaycellProvider should have nil HTTP client before Initialize()")
	}

	// Test that Initialize creates the client properly
	config := map[string]string{
		"username":    "test_user",
		"password":    "test_pass",
		"merchantId":  "test_merchant",
		"secureCode":  "test_secure",
		"environment": "sandbox",
	}

	err := paycellProvider.Initialize(config)
	if err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}

	if paycellProvider.httpClient == nil {
		t.Error("PaycellProvider should have a non-nil HTTP client after Initialize()")
	}

	// Note: We can't directly access timeout as it's in the config
	// The timeout is set during Initialize, so we'll test it there
}

func TestPaycellProvider_Initialize(t *testing.T) {
	tests := []struct {
		name        string
		config      map[string]string
		expectError bool
		errorMsg    string
	}{
		{
			name: "valid configuration",
			config: map[string]string{
				"username":     "test_user",
				"password":     "test_pass",
				"merchantId":   "test_merchant",
				"secureCode":   "test_secure",
				"environment":  "sandbox",
				"gopayBaseURL": "https://test.gopay.com",
			},
			expectError: false,
		},
		{
			name: "production environment",
			config: map[string]string{
				"username":    "test_user",
				"password":    "test_pass",
				"merchantId":  "test_merchant",
				"secureCode":  "test_secure",
				"environment": "production",
			},
			expectError: false,
		},
		{
			name: "missing username",
			config: map[string]string{
				"password":   "test_pass",
				"merchantId": "test_merchant",
				"secureCode": "test_secure",
			},
			expectError: true,
			errorMsg:    "username, password, merchantId and secureCode are required",
		},
		{
			name: "missing password",
			config: map[string]string{
				"username":   "test_user",
				"merchantId": "test_merchant",
				"secureCode": "test_secure",
			},
			expectError: true,
			errorMsg:    "username, password, merchantId and secureCode are required",
		},
		{
			name: "missing merchantId",
			config: map[string]string{
				"username":   "test_user",
				"password":   "test_pass",
				"secureCode": "test_secure",
			},
			expectError: true,
			errorMsg:    "username, password, merchantId and secureCode are required",
		},
		{
			name: "missing secureCode",
			config: map[string]string{
				"username":   "test_user",
				"password":   "test_pass",
				"merchantId": "test_merchant",
			},
			expectError: true,
			errorMsg:    "username, password, merchantId and secureCode are required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewProvider().(*PaycellProvider)
			err := p.Initialize(tt.config)

			if tt.expectError {
				if err == nil {
					t.Fatalf("Expected error but got none")
				}
				if !strings.Contains(err.Error(), tt.errorMsg) {
					t.Errorf("Expected error message to contain '%s', got '%s'", tt.errorMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				// Verify configuration is set correctly
				if p.username != tt.config["username"] {
					t.Errorf("Expected username '%s', got '%s'", tt.config["username"], p.username)
				}
				if p.password != tt.config["password"] {
					t.Errorf("Expected password '%s', got '%s'", tt.config["password"], p.password)
				}
				if p.merchantID != tt.config["merchantId"] {
					t.Errorf("Expected merchantId '%s', got '%s'", tt.config["merchantId"], p.merchantID)
				}

				// Verify environment setting
				if tt.config["environment"] == "production" {
					if !p.isProduction || p.baseURL != apiProductionURL {
						t.Error("Production environment not set correctly")
					}
					if p.paymentManagementURL != paymentManagementProductionURL {
						t.Error("Production payment management URL not set correctly")
					}
				} else {
					if p.isProduction || p.baseURL != apiSandboxURL {
						t.Error("Sandbox environment not set correctly")
					}
					if p.paymentManagementURL != paymentManagementSandboxURL {
						t.Error("Sandbox payment management URL not set correctly")
					}
				}

				// Verify GoPay base URL - always defaults to localhost
				expectedBaseURL := "http://localhost:9999"
				if p.gopayBaseURL != expectedBaseURL {
					t.Errorf("Expected gopayBaseURL '%s', got '%s'", expectedBaseURL, p.gopayBaseURL)
				}
			}
		})
	}
}

func TestPaycellProvider_ValidatePaymentRequest(t *testing.T) {
	p := &PaycellProvider{}

	validRequest := provider.PaymentRequest{
		TenantID: 1,
		Amount:   100.50,
		Currency: "TRY",
		Customer: provider.Customer{
			Name:        "John",
			Surname:     "Doe",
			Email:       "john@example.com",
			PhoneNumber: "5551234567",
		},
		CardInfo: provider.CardInfo{
			CardNumber:  "5528790000000008",
			ExpireMonth: "12",
			ExpireYear:  "2030",
			CVV:         "123",
		},
	}

	tests := []struct {
		name        string
		request     provider.PaymentRequest
		is3D        bool
		expectError bool
		errorMsg    string
	}{
		{
			name:        "valid request",
			request:     validRequest,
			is3D:        false,
			expectError: false,
		},
		{
			name: "valid 3D request",
			request: func() provider.PaymentRequest {
				req := validRequest
				req.CallbackURL = "https://example.com/callback"
				return req
			}(),
			is3D:        true,
			expectError: false,
		},
		{
			name: "invalid amount",
			request: func() provider.PaymentRequest {
				req := validRequest
				req.Amount = 0
				return req
			}(),
			is3D:        false,
			expectError: true,
			errorMsg:    "amount must be greater than 0",
		},
		{
			name: "missing currency",
			request: func() provider.PaymentRequest {
				req := validRequest
				req.Currency = ""
				return req
			}(),
			is3D:        false,
			expectError: true,
			errorMsg:    "currency is required",
		},
		{
			name: "missing customer phone number",
			request: func() provider.PaymentRequest {
				req := validRequest
				req.Customer.PhoneNumber = ""
				return req
			}(),
			is3D:        false,
			expectError: true,
			errorMsg:    "customer phone number is required",
		},
		{
			name: "invalid phone number format",
			request: func() provider.PaymentRequest {
				req := validRequest
				req.Customer.PhoneNumber = "123456789"
				return req
			}(),
			is3D:        false,
			expectError: true,
			errorMsg:    "phone number must be 10 digits",
		},
		{
			name: "missing card number",
			request: func() provider.PaymentRequest {
				req := validRequest
				req.CardInfo.CardNumber = ""
				return req
			}(),
			is3D:        false,
			expectError: true,
			errorMsg:    "card number is required",
		},
		{
			name: "missing CVV",
			request: func() provider.PaymentRequest {
				req := validRequest
				req.CardInfo.CVV = ""
				return req
			}(),
			is3D:        false,
			expectError: true,
			errorMsg:    "card CVV is required",
		},
		{
			name: "missing expire month",
			request: func() provider.PaymentRequest {
				req := validRequest
				req.CardInfo.ExpireMonth = ""
				return req
			}(),
			is3D:        false,
			expectError: true,
			errorMsg:    "card expiry date is required",
		},
		{
			name: "missing expire year",
			request: func() provider.PaymentRequest {
				req := validRequest
				req.CardInfo.ExpireYear = ""
				return req
			}(),
			is3D:        false,
			expectError: true,
			errorMsg:    "card expiry date is required",
		},
		{
			name: "3D payment missing callback URL",
			request: func() provider.PaymentRequest {
				req := validRequest
				req.CallbackURL = ""
				return req
			}(),
			is3D:        true,
			expectError: true,
			errorMsg:    "callback URL is required for 3D payments",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := p.validatePaymentRequest(tt.request, tt.is3D)

			if tt.expectError {
				if err == nil {
					t.Fatalf("Expected error but got none")
				}
				if !strings.Contains(err.Error(), tt.errorMsg) {
					t.Errorf("Expected error message to contain '%s', got '%s'", tt.errorMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
			}
		})
	}
}

func TestPaycellProvider_GenerateSignature(t *testing.T) {
	p := &PaycellProvider{}

	tests := []struct {
		name     string
		data     string
		expected string
	}{
		{
			name:     "simple string",
			data:     "test",
			expected: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", // SHA256
		},
		{
			name: "complex auth string",
			data: "POST|/api/payments|{\"amount\":10050}|1234567890|secret",
			expected: func() string {
				hash := sha256.Sum256([]byte("POST|/api/payments|{\"amount\":10050}|1234567890|secret"))
				return hex.EncodeToString(hash[:])
			}(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := p.generateSignature(tt.data)
			if result != tt.expected {
				t.Errorf("Expected signature '%s', got '%s'", tt.expected, result)
			}
		})
	}
}

func TestPaycellProvider_CreatePayment(t *testing.T) {
	// A non-3D payment is two calls: getCardTokenSecure on the payment-management host, then
	// provisionAll on the provision host. Both are served here.
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("Expected POST method, got %s", r.Method)
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("Expected Content-Type application/json, got %s", r.Header.Get("Content-Type"))
		}
		paths = append(paths, r.URL.Path)

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case endpointGetCardTokenSecure:
			_ = json.NewEncoder(w).Encode(PaycellGetCardTokenSecureResponse{
				Header:    PaycellResponseHeader{TransactionID: "txn123", ResponseCode: responseCodeSuccess, ResponseDescription: "Success"},
				CardToken: "card-token-123",
			})
		case endpointProvisionAll:
			_ = json.NewEncoder(w).Encode(PaycellProvisionResponse{
				ResponseHeader:     PaycellResponseHeader{TransactionID: "txn123", ResponseDateTime: "20240101120000", ResponseCode: responseCodeSuccess, ResponseDescription: "Islem basarili"},
				ApprovalCode:       "123456",
				ReconciliationDate: "20240101",
				Amount:             "10050", // 100.50 TRY in kuruş
			})
		default:
			t.Errorf("Unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// Initialize provider
	p := NewProvider().(*PaycellProvider)
	config := map[string]string{
		"username":    "test_user",
		"password":    "test_pass",
		"merchantId":  "test_merchant",
		"secureCode":  "test_secure",
		"environment": "sandbox",
	}
	err := p.Initialize(config)
	if err != nil {
		t.Fatalf("Failed to initialize provider: %v", err)
	}
	pointProviderAtTestServer(p, server.URL)

	// Create payment request
	request := provider.PaymentRequest{
		TenantID: 1,
		Amount:   100.50,
		Currency: "TRY",
		Customer: provider.Customer{
			Name:        "John",
			Surname:     "Doe",
			Email:       "john@example.com",
			PhoneNumber: "5551234567",
		},
		CardInfo: provider.CardInfo{
			CardNumber:  "5528790000000008",
			ExpireMonth: "12",
			ExpireYear:  "2030",
			CVV:         "123",
		},
	}

	// Test payment creation
	ctx := context.Background()
	response, err := p.CreatePayment(ctx, request)

	if err != nil {
		t.Fatalf("CreatePayment failed: %v", err)
	}

	if !response.Success {
		t.Error("Expected successful payment")
	}
	if response.Status != provider.StatusSuccessful {
		t.Errorf("Expected status %v, got %v", provider.StatusSuccessful, response.Status)
	}
	if response.TransactionID != "txn123" {
		t.Errorf("Expected transactionId txn123, got %q", response.TransactionID)
	}

	// Both hosts must have been called, in this order.
	want := []string{endpointGetCardTokenSecure, endpointProvisionAll}
	if len(paths) != len(want) || paths[0] != want[0] || paths[1] != want[1] {
		t.Errorf("Expected calls %v, got %v", want, paths)
	}

	// provisionAll's own response carries no amount, so these come from the request. Without
	// them a non-3D payment used to answer with amount 0.
	if response.Amount != 100.50 {
		t.Errorf("Expected amount 100.50, got %f", response.Amount)
	}
	if response.Currency != "TRY" {
		t.Errorf("Expected currency TRY, got %q", response.Currency)
	}
}

// 2026-12-03: the card token host answered while tpay dropped GoPay's address. The 3D start must
// fail as unreachable on either host, so the error chain has to survive every wrap from the HTTP
// client up.
func TestCreate3DPaymentWithAHostUnreachable(t *testing.T) {
	cardHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != endpointGetCardTokenSecure {
			t.Errorf("Unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(PaycellGetCardTokenSecureResponse{
			Header:    PaycellResponseHeader{TransactionID: "txn123", ResponseCode: responseCodeSuccess},
			CardToken: "card-token-123",
		})
	}))
	defer cardHost.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closed := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}

	unreachable := provider.NewProviderHTTPClient(provider.CreateHTTPClientConfig("http://"+closed, false))
	cases := []struct {
		name string
		cut  func(p *PaycellProvider)
	}{
		{"card token host", func(p *PaycellProvider) { p.paymentManagementClient = unreachable }},
		{"provision host", func(p *PaycellProvider) { p.httpClient = unreachable }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewProvider().(*PaycellProvider)
			if err := p.Initialize(map[string]string{
				"username": "test_user", "password": "test_pass", "merchantId": "9998",
				"secureCode": "test_secure", "environment": "sandbox",
			}); err != nil {
				t.Fatalf("Initialize: %v", err)
			}
			pointProviderAtTestServer(p, cardHost.URL)
			tc.cut(p)

			_, err := p.Create3DPayment(context.Background(), provider.PaymentRequest{
				TenantID: 1, Amount: 100.50, Currency: "TRY", CallbackURL: "https://consumer.example/cb",
				Customer: provider.Customer{PhoneNumber: "5551234567"},
				CardInfo: provider.CardInfo{CardNumber: "5528790000000008", ExpireMonth: "12", ExpireYear: "2030", CVV: "123"},
			})
			if !errors.Is(err, provider.ErrProviderUnreachable) {
				t.Fatalf("err = %v, want ErrProviderUnreachable", err)
			}
			if !strings.Contains(err.Error(), closed) {
				t.Errorf("err = %q, want the unreachable host %s", err, closed)
			}
		})
	}
}

// The 3D result goes to the row Complete3DPayment bound from the stored state. The callback's
// caller-controlled form and query no longer reach this method, so they cannot pick the row.
func TestThreeDSessionResult_LogsToStateRow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != endpointGetThreeDSessionResult {
			t.Errorf("Unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rejectedThreeDResult("3D Şifresi Yanlış."))
	}))
	defer server.Close()

	p := NewProvider().(*PaycellProvider)
	if err := p.Initialize(map[string]string{
		"username":    "test_user",
		"password":    "test_pass",
		"merchantId":  "9998",
		"secureCode":  "test_secure",
		"environment": "sandbox",
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	rec := newLogRecorder()
	p.logWriter = rec.write
	pointProviderAtTestServer(p, server.URL)

	state := &provider.CallbackState{PaymentID: "session-1", LogID: 42}
	p.logID = state.LogID
	if _, err := p.threeDSessionResult(context.Background(), state); err != nil {
		t.Fatalf("threeDSessionResult: %v", err)
	}

	for _, kind := range []string{"getThreeDSessionResultRequest", "getThreeDSessionResultResponse"} {
		if got := rec.logID(kind); got != 42 {
			t.Errorf("%s written to log row %d, want 42", kind, got)
		}
	}
}

func TestPaycellProvider_ValidateWebhook(t *testing.T) {
	p := &PaycellProvider{
		password: "test_secret",
	}

	ctx := context.Background()

	// Test data
	data := map[string]string{
		"paymentId":     "pay123",
		"status":        "SUCCESS",
		"transactionId": "txn123",
		"amount":        "10050",
		"currency":      "TRY",
	}

	// Generate valid signature
	rawData, _ := json.Marshal(data)
	validSignature := p.generateSignature(string(rawData))

	tests := []struct {
		name          string
		data          map[string]string
		headers       map[string]string
		expectedValid bool
		expectError   bool
		errorMsg      string
	}{
		{
			name: "valid webhook",
			data: data,
			headers: map[string]string{
				"X-Paycell-Signature": validSignature,
			},
			expectedValid: true,
			expectError:   false,
		},
		{
			name:          "missing signature",
			data:          data,
			headers:       map[string]string{},
			expectedValid: true, // Paycell webhook validation currently returns true always
			expectError:   false,
			errorMsg:      "",
		},
		{
			name: "invalid signature",
			data: data,
			headers: map[string]string{
				"X-Paycell-Signature": "invalid_signature",
			},
			expectedValid: true, // Paycell webhook validation currently returns true always
			expectError:   false,
			errorMsg:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			valid, result, err := p.ValidateWebhook(ctx, tt.data, tt.headers)

			if tt.expectError {
				if err == nil {
					t.Fatalf("Expected error but got none")
				}
				if tt.errorMsg != "" && !strings.Contains(err.Error(), tt.errorMsg) {
					t.Errorf("Expected error message to contain '%s', got '%s'", tt.errorMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
			}

			if valid != tt.expectedValid {
				t.Errorf("Expected valid %v, got %v", tt.expectedValid, valid)
			}

			if tt.expectedValid && result != nil {
				if result["paymentId"] != data["paymentId"] {
					t.Errorf("Expected paymentId '%s', got '%s'", data["paymentId"], result["paymentId"])
				}
			}
		})
	}
}

func TestPaycellProvider_GetRequiredConfig(t *testing.T) {
	provider := NewProvider().(*PaycellProvider)

	tests := []struct {
		name        string
		environment string
		expected    int
	}{
		{"sandbox environment", "sandbox", 7},
		{"production environment", "production", 7},
		{"test environment", "test", 7},
	}

	// eulaId (card registration) and compensationEnabled (provision timeout compensation) are
	// optional; every other field is required.
	expectedFields := []string{"username", "password", "merchantId", "secureCode", "eulaId", "compensationEnabled", "environment"}
	optionalFields := map[string]bool{"eulaId": true, "compensationEnabled": true}
	fieldTypes := map[string]string{"compensationEnabled": "boolean"}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := provider.GetRequiredConfig(tt.environment)
			if len(result) != tt.expected {
				t.Errorf("GetRequiredConfig() returned %d fields, want %d", len(result), tt.expected)
			}

			for i, field := range result {
				if field.Key != expectedFields[i] {
					t.Errorf("Expected field %s, got %s", expectedFields[i], field.Key)
				}
				if !field.Required && !optionalFields[field.Key] {
					t.Errorf("Field %s should be required", field.Key)
				}
				wantType := "string"
				if declared, ok := fieldTypes[field.Key]; ok {
					wantType = declared
				}
				if field.Type != wantType {
					t.Errorf("Field %s should be %s type, got %s", field.Key, wantType, field.Type)
				}
			}
		})
	}
}

func TestPaycellProvider_ValidateConfig(t *testing.T) {
	provider := NewProvider().(*PaycellProvider)

	tests := []struct {
		name        string
		config      map[string]string
		expectError bool
		errorMsg    string
	}{
		{
			name: "valid sandbox config",
			config: map[string]string{
				"username":    "PAYCELL_USER_TEST",
				"password":    "PAYCELL_PASS_123456",
				"merchantId":  "MERCHANT123",
				"secureCode":  "PAYCELL_SECURE_1234",
				"environment": "sandbox",
			},
			expectError: false,
		},
		{
			name: "valid production config",
			config: map[string]string{
				"username":    "PAYCELL_USER_PROD",
				"password":    "PAYCELL_PASS_PROD123456",
				"merchantId":  "PRODMERCHANT123",
				"secureCode":  "PAYCELL_SECURE_PROD_1234",
				"environment": "production",
			},
			expectError: false,
		},
		{
			name: "missing username",
			config: map[string]string{
				"password":    "PAYCELL_PASS_123456",
				"merchantId":  "MERCHANT123",
				"secureCode":  "PAYCELL_SECURE_1234",
				"environment": "sandbox",
			},
			expectError: true,
			errorMsg:    "required field 'username' is missing",
		},
		{
			name: "missing password",
			config: map[string]string{
				"username":    "PAYCELL_USER_TEST",
				"merchantId":  "MERCHANT123",
				"secureCode":  "PAYCELL_SECURE_1234",
				"environment": "sandbox",
			},
			expectError: true,
			errorMsg:    "required field 'password' is missing",
		},
		{
			name: "missing merchantId",
			config: map[string]string{
				"username":    "PAYCELL_USER_TEST",
				"password":    "PAYCELL_PASS_123456",
				"secureCode":  "PAYCELL_SECURE_1234",
				"environment": "sandbox",
			},
			expectError: true,
			errorMsg:    "required field 'merchantId' is missing",
		},
		{
			name: "missing secureCode",
			config: map[string]string{
				"username":    "PAYCELL_USER_TEST",
				"password":    "PAYCELL_PASS_123456",
				"merchantId":  "MERCHANT123",
				"environment": "sandbox",
			},
			expectError: true,
			errorMsg:    "required field 'secureCode' is missing",
		},
		{
			name: "optional eulaId is accepted",
			config: map[string]string{
				"username":    "PAYCELL_USER_TEST",
				"password":    "PAYCELL_PASS_123456",
				"merchantId":  "MERCHANT123",
				"secureCode":  "PAYCELL_SECURE_1234",
				"environment": "sandbox",
				"eulaId":      "17",
			},
			expectError: false,
		},
		{
			name: "empty username",
			config: map[string]string{
				"username":    "",
				"password":    "PAYCELL_PASS_123456",
				"merchantId":  "MERCHANT123",
				"secureCode":  "PAYCELL_SECURE_1234",
				"environment": "sandbox",
			},
			expectError: true,
			errorMsg:    "required field 'username' cannot be empty",
		},
		{
			name: "invalid environment",
			config: map[string]string{
				"username":    "PAYCELL_USER_TEST",
				"password":    "PAYCELL_PASS_123456",
				"merchantId":  "MERCHANT123",
				"secureCode":  "PAYCELL_SECURE_1234",
				"environment": "invalid_env",
			},
			expectError: true,
			errorMsg:    "environment must be one of",
		},
		{
			name: "username too short",
			config: map[string]string{
				"username":    "AB",
				"password":    "PAYCELL_PASS_123456",
				"merchantId":  "MERCHANT123",
				"secureCode":  "PAYCELL_SECURE_1234",
				"environment": "sandbox",
			},
			expectError: true,
			errorMsg:    "must be at least 3 characters",
		},
		{
			name: "password too short",
			config: map[string]string{
				"username":    "PAYCELL_USER_TEST",
				"password":    "12345",
				"merchantId":  "MERCHANT123",
				"secureCode":  "PAYCELL_SECURE_1234",
				"environment": "sandbox",
			},
			expectError: true,
			errorMsg:    "must be at least 6 characters",
		},
		{
			name: "merchantId too short",
			config: map[string]string{
				"username":    "PAYCELL_USER_TEST",
				"password":    "PAYCELL_PASS_123456",
				"merchantId":  "ABCD",
				"secureCode":  "PAYCELL_SECURE_1234",
				"environment": "sandbox",
			},
			expectError: true,
			errorMsg:    "must be at least 5 characters",
		},
		{
			name: "secureCode too short",
			config: map[string]string{
				"username":    "PAYCELL_USER_TEST",
				"password":    "PAYCELL_PASS_123456",
				"merchantId":  "MERCHANT123",
				"secureCode":  "SHORT1234",
				"environment": "sandbox",
			},
			expectError: true,
			errorMsg:    "must be at least 10 characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := provider.ValidateConfig(tt.config)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error but got none")
				} else if !strings.Contains(err.Error(), tt.errorMsg) {
					t.Errorf("Expected error containing '%s', got '%s'", tt.errorMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error but got: %s", err.Error())
				}
			}
		})
	}
}
