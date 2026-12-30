package v1

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-playground/validator/v10"
	"github.com/mstgnz/gopay/handler"
	"github.com/mstgnz/gopay/infra/auth"
	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/infra/middle"
	"github.com/mstgnz/gopay/infra/postgres"
	"github.com/mstgnz/gopay/provider"
)

// requireTestDB skips unless a throwaway test database is configured: these tests write rows.
func requireTestDB(t testing.TB) {
	t.Helper()
	if os.Getenv("DB_HOST") == "" || !strings.HasSuffix(os.Getenv("DB_NAME"), "_test") {
		t.Skip("needs DB_HOST and a DB_NAME ending in _test")
	}
}

const (
	flowEnv      = "sandbox"
	flowProvider = "paycell" // the log table the flows write to; the bank behind it is fakeBank
	adminTenant  = 1         // created by .github/ci-seed.sql
)

var flowSequence atomic.Int64

// unique returns a reference no other test or run uses.
func unique(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), flowSequence.Add(1))
}

// flow is the API as cmd/main.go mounts it, over the test database.
type flow struct {
	t       testing.TB
	router  http.Handler
	tenants *auth.TenantService
	pg      *postgres.Logger
}

func newFlow(t testing.TB) *flow {
	t.Helper()
	requireTestDB(t)
	// The limits have their own tests; here a burst must reach the locks behind them.
	for _, name := range []string{"TENANT_GLOBAL_RATE_LIMIT", "TENANT_PAYMENT_RATE_LIMIT", "TENANT_REFUND_RATE_LIMIT", "TENANT_STATUS_RATE_LIMIT", "UNAUTHENTICATED_RATE_LIMIT"} {
		t.Setenv(name, "1000000")
	}
	return newFlowWithLimits(t)
}

// newFlowWithLimits mounts the API with whatever rate limits the environment holds.
func newFlowWithLimits(t testing.TB) *flow {
	t.Helper()
	db := config.App().DB
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	jwt := auth.NewJWTServiceWithSecret(hex.EncodeToString(secret), time.Hour)
	tenants := auth.NewTenantService(db, jwt)
	pg := postgres.NewLogger(db)
	providerConfig := config.NewProviderConfig()
	payments := provider.NewPaymentService(provider.NewDBPaymentLogger(db), provider.NewPaymentStore(db.DB))
	paymentHandler := handler.NewPaymentHandler(payments, validator.New())
	healthHandler := handler.NewHealthHandler(db.DB, pg, payments, providerConfig)
	limiter := middle.NewTenantRateLimiter()

	r := chi.NewRouter()
	r.Use(middle.PanicRecoveryMiddleware(), middle.ClientIP(), middle.SecurityHeadersMiddleware(), middle.RequestValidationMiddleware())
	r.Get("/health", healthHandler.CheckHealth)
	r.Route("/v1/callback", func(r chi.Router) {
		r.Use(middle.TenantRateLimitMiddleware(limiter))
		r.HandleFunc("/{provider}", paymentHandler.HandleCallback)
	})
	r.Route("/v1/auth", func(r chi.Router) {
		h := handler.NewAuthHandler(tenants, jwt, validator.New())
		r.Post("/login", h.Login)
		r.Post("/register", h.Register)
		r.Post("/refresh", h.RefreshToken)
		r.Get("/validate", h.ValidateToken)
		r.Group(func(r chi.Router) {
			r.Use(middle.TenantAuth(jwt, tenants, limiter))
			r.Post("/create-tenant", h.CreateTenant)
			r.Post("/logout", h.Logout)
			r.Post("/change-password", h.ChangePassword)
			r.Get("/profile", h.GetProfile)
		})
	})
	r.Route("/v1", func(r chi.Router) {
		r.Use(middle.TenantAuth(jwt, tenants, limiter))
		Routes(r, pg, payments, providerConfig)
		r.Get("/rate-limit/stats", handler.NewTenantRateLimitHandler(limiter).GetTenantStats)
		r.Get("/health/details", healthHandler.CheckHealthDetails)
	})
	return &flow{t: t, router: r, tenants: tenants, pg: pg}
}

// tenant is one consumer of the API.
type tenant struct {
	*flow
	id       int
	username string
	password string
	token    string
}

// newTenant creates a consumer and removes it with every row written for it.
func (f *flow) newTenant() *tenant {
	f.t.Helper()
	name, password := unique("flow"), unique("pw")
	row, err := f.tenants.CreateTenant(auth.CreateTenantRequest{Username: name, Password: password})
	if err != nil {
		f.t.Fatalf("create tenant: %v", err)
	}
	f.t.Cleanup(func() { deleteTenant(f.t, row.ID) })
	return f.as(row, password)
}

func (f *flow) as(row *auth.Tenant, password string) *tenant {
	f.t.Helper()
	issued, err := f.tenants.IssueToken(row)
	if err != nil {
		f.t.Fatalf("issue token: %v", err)
	}
	return &tenant{flow: f, id: row.ID, username: row.Username, password: password, token: issued.Token}
}

func (f *flow) admin() *tenant {
	f.t.Helper()
	row, err := f.tenants.GetTenantByID(adminTenant)
	if err != nil {
		f.t.Fatalf("admin tenant: %v", err)
	}
	return f.as(row, "")
}

func deleteTenant(t testing.TB, id int) {
	t.Helper()
	tables := []string{"payment_operations", "payments", "callbacks", "saved_cards", "tenant_configs"}
	for _, table := range append(tables, provider.GetAvailableProviders()...) {
		if _, err := config.App().DB.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1`, id); err != nil {
			t.Errorf("clean %s of tenant %d: %v", table, id, err)
		}
	}
	if _, err := config.App().DB.Exec(`DELETE FROM tenants WHERE id = $1`, id); err != nil {
		t.Errorf("delete tenant %d: %v", id, err)
	}
}

// answer is a decoded API response.
type answer struct {
	Status     int
	Success    bool            `json:"success"`
	Message    string          `json:"message"`
	Error      string          `json:"error"`
	ErrorCode  string          `json:"errorCode"`
	ResultCode string          `json:"resultCode"`
	Data       json.RawMessage `json:"data"`
	Body       string
	Header     http.Header
}

func (a answer) into(t testing.TB, dst any) {
	t.Helper()
	if err := json.Unmarshal(a.Data, dst); err != nil {
		t.Fatalf("decode data of %s: %v", a.Body, err)
	}
}

func (a answer) data(t testing.TB) map[string]any {
	t.Helper()
	m := map[string]any{}
	a.into(t, &m)
	return m
}

// want fails the test unless the answer has the status.
func (a answer) want(t testing.TB, status int) answer {
	t.Helper()
	if a.Status != status {
		t.Fatalf("status %d, want %d: %s", a.Status, status, a.Body)
	}
	return a
}

// send makes a request with a token; body is a JSON string, a value to encode, or nil.
func (f *flow) send(token, method, path string, body any) answer {
	f.t.Helper()
	var payload []byte
	switch b := body.(type) {
	case nil:
	case string:
		payload = []byte(b)
	default:
		var err error
		if payload, err = json.Marshal(b); err != nil {
			f.t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return f.serve(req)
}

func (f *flow) serve(req *http.Request) answer {
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	a := answer{Status: rec.Code, Body: rec.Body.String(), Header: rec.Header()}
	_ = json.Unmarshal(rec.Body.Bytes(), &a) // a 3D callback answers HTML
	return a
}

func (c *tenant) do(method, path string, body any) answer {
	c.t.Helper()
	return c.send(c.token, method, path, body)
}

// pay is c.do on a payment route of the flow provider.
func (c *tenant) pay(method, path string, body any) answer {
	c.t.Helper()
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return c.do(method, "/v1/payments/"+flowProvider+path+sep+"environment="+flowEnv, body)
}

func startBody(reference string, amount float64, use3D bool) map[string]any {
	return map[string]any{
		"id": reference, "amount": amount, "currency": "TRY", "use3D": use3D,
		"callbackUrl": "https://shop.example/return", "sessionId": "session-" + reference,
		"customer": map[string]any{"name": "Test", "surname": "Payer", "email": "payer@example.com"},
		"cardInfo": map[string]any{"cardHolderName": "Test Payer", "cardNumber": "4111111111111111", "expireMonth": "12", "expireYear": "2030", "cvv": "123"},
	}
}

// start makes a non-3D payment and returns its payment id.
func (c *tenant) start(amount float64) string {
	c.t.Helper()
	var paid provider.PaymentResponse
	c.pay(http.MethodPost, "", startBody(unique("order"), amount, false)).want(c.t, http.StatusOK).into(c.t, &paid)
	if !paid.Success || paid.PaymentID == "" {
		c.t.Fatalf("payment did not succeed: %+v", paid)
	}
	return paid.PaymentID
}

// payerReturns posts the bank's 3D form to the callback URL the bank was given.
func (f *flow) payerReturns(callbackURL string, form url.Values) answer {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, callbackURL, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return f.serve(req)
}

// decodeAnswer reads a response that came over a real connection.
func decodeAnswer(resp *http.Response) (answer, error) {
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	a := answer{Status: resp.StatusCode, Body: string(body), Header: resp.Header}
	_ = json.Unmarshal(body, &a)
	return a, err
}

func paymentsPath(path string) string {
	return "/v1/payments/" + flowProvider + path + "?environment=" + flowEnv
}

func encode(t testing.TB, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func count(t testing.TB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := config.App().DB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// bankPayment is one payment at the fake bank.
type bankPayment struct {
	amount    float64
	status    provider.PaymentStatus
	refunded  float64
	callback  string
	refunds   int
	cancelled bool
}

// bankLedger is the bank's own record, shared by every clone GetProvider hands out.
type bankLedger struct {
	mu       sync.Mutex
	payments map[string]*bankPayment
	cards    map[string]string // provider card id to msisdn
	calls    map[string]int
	delay    time.Duration

	// startErr fails a start before the bank acts; lostAnswer makes the bank act and then lose the reply.
	startErr   error
	lostAnswer error
	declined   bool
}

// fakeBank is a provider whose bank keeps state, so a second charge or refund is visible as money.
type fakeBank struct{ *bankLedger }

// useFakeBank puts a fresh bank behind the tenant's flow provider.
func (c *tenant) useFakeBank() *bankLedger {
	c.t.Helper()
	bank := &bankLedger{payments: map[string]*bankPayment{}, cards: map[string]string{}, calls: map[string]int{}}
	cache := provider.GetProviderCache()
	cache.Set(c.id, flowProvider, flowEnv, fakeBank{bank})
	c.t.Cleanup(func() { cache.Delete(c.id, flowProvider, flowEnv) })
	return bank
}

func (b *bankLedger) set(change func(*bankLedger)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(b)
}

func (b *bankLedger) payment(id string) bankPayment {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p := b.payments[id]; p != nil {
		return *p
	}
	return bankPayment{}
}

func (b *bankLedger) called(kind string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[kind]
}

func (b *bankLedger) enter(kind string) {
	b.mu.Lock()
	b.calls[kind]++
	delay := b.delay
	b.mu.Unlock()
	time.Sleep(delay) // outside the lock: simultaneous calls overlap at a real bank
}

func (b fakeBank) Initialize(map[string]string) error              { return nil }
func (b fakeBank) GetRequiredConfig(string) []provider.ConfigField { return nil }
func (b fakeBank) ValidateConfig(map[string]string) error          { return nil }
func (b fakeBank) Clone() provider.PaymentProvider                 { return b }

func (b fakeBank) charge(kind string, amount float64, status provider.PaymentStatus) (*provider.PaymentResponse, error) {
	b.enter(kind)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.startErr != nil {
		return nil, b.startErr
	}
	id := unique("bank")
	b.payments[id] = &bankPayment{amount: amount, status: status}
	return &provider.PaymentResponse{Success: true, Status: status, PaymentID: id, TransactionID: "tx-" + id, Amount: amount, Currency: "TRY", Message: "Approved"}, nil
}

func (b fakeBank) CreatePayment(_ context.Context, r provider.PaymentRequest) (*provider.PaymentResponse, error) {
	return b.charge("payment", r.Amount, provider.StatusSuccessful)
}

func (b fakeBank) start3D(ctx context.Context, state provider.CallbackState) (*provider.PaymentResponse, error) {
	resp, err := b.charge("payment3d", state.Amount, provider.StatusPending)
	if err != nil {
		return nil, err
	}
	state.PaymentID, state.Provider, state.Currency = resp.PaymentID, flowProvider, "TRY"
	token, err := provider.StoreCallbackState(ctx, state)
	if err != nil {
		return nil, err
	}
	b.set(func(l *bankLedger) {
		l.payments[resp.PaymentID].callback = "/v1/callback/" + flowProvider + "?state=" + token
	})
	resp.HTML = "<form>3D</form>"
	resp.Status = provider.StatusSuccessful // as Paycell answers a session it opened; GoPay must say pending
	return resp, nil
}

func (b fakeBank) Create3DPayment(ctx context.Context, r provider.PaymentRequest) (*provider.PaymentResponse, error) {
	return b.start3D(ctx, provider.CallbackState{TenantID: r.TenantID, OriginalCallback: r.CallbackURL, Amount: r.Amount,
		LogID: r.LogID, Environment: r.Environment, ClientIP: r.ClientIP, SessionID: r.SessionID})
}

func (b fakeBank) Complete3DPayment(_ context.Context, state *provider.CallbackState, data map[string]string) (*provider.PaymentResponse, error) {
	b.enter("complete3d")
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.payments[state.PaymentID]
	resp := &provider.PaymentResponse{PaymentID: state.PaymentID, RedirectURL: state.OriginalCallback, Amount: p.amount, Currency: state.Currency}
	if data["bankResult"] == "broken" {
		resp.Status = provider.StatusFailed
		return resp, errors.New("bank answer not readable")
	}
	resp.Success = data["bankResult"] == "ok"
	resp.Status = provider.StatusFailed
	if resp.Success {
		resp.Status = provider.StatusSuccessful
	} else {
		resp.ErrorCode = "3D_REJECTED"
	}
	p.status = resp.Status
	return resp, nil
}

func (b fakeBank) GetPaymentStatus(_ context.Context, r provider.GetPaymentStatusRequest) (*provider.PaymentResponse, error) {
	b.enter("status")
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.payments[r.PaymentID]
	if p == nil {
		return nil, errors.New("payment not found")
	}
	return &provider.PaymentResponse{Success: p.status == provider.StatusSuccessful, Status: p.status, PaymentID: r.PaymentID, Amount: p.amount, Currency: "TRY"}, nil
}

func (b fakeBank) CancelPayment(_ context.Context, r provider.CancelRequest) (*provider.PaymentResponse, error) {
	b.enter("cancel")
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.payments[r.PaymentID]
	if b.declined || p == nil {
		return &provider.PaymentResponse{Status: provider.StatusFailed, PaymentID: r.PaymentID, ErrorCode: "DECLINED", Message: "Cancel refused", Declined: true}, nil
	}
	p.cancelled, p.status = true, provider.StatusCancelled
	if b.lostAnswer != nil {
		return nil, b.lostAnswer
	}
	return &provider.PaymentResponse{Success: true, Status: provider.StatusCancelled, PaymentID: r.PaymentID, Message: "Cancelled"}, nil
}

func (b fakeBank) RefundPayment(_ context.Context, r provider.RefundRequest) (*provider.RefundResponse, error) {
	b.enter("refund")
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.payments[r.PaymentID]
	if b.declined || p == nil {
		return &provider.RefundResponse{Status: "failed", PaymentID: r.PaymentID, ErrorCode: "DECLINED", Message: "Refund refused", Declined: true}, nil
	}
	amount := r.RefundAmount
	if amount == 0 {
		amount = p.amount
	}
	p.refunded += amount
	p.refunds++
	if b.lostAnswer != nil {
		return nil, b.lostAnswer
	}
	return &provider.RefundResponse{Success: true, Status: "refunded", PaymentID: r.PaymentID, RefundID: unique("refund"), RefundAmount: amount, Message: "Refunded"}, nil
}

func (b fakeBank) GetInstallmentCount(_ context.Context, r provider.InstallmentInquireRequest) (provider.InstallmentInquireResponse, error) {
	b.enter("installments")
	return provider.InstallmentInquireResponse{Amount: r.Amount, Installments: map[string][]provider.InstallmentInfo{"BANK": {{Installment: 3, Commission: 1.5}}}}, b.startErr
}

func (b fakeBank) GetCommission(_ context.Context, r provider.CommissionRequest) (provider.CommissionResponse, error) {
	b.enter("commission")
	return provider.CommissionResponse{Success: true, Message: "ok", NetAmount: r.Amount}, b.startErr
}

func (b fakeBank) ValidateWebhook(context.Context, map[string]string, map[string]string) (bool, map[string]string, error) {
	return false, nil, nil
}

func (b fakeBank) SendCardOTP(context.Context, provider.CardOTPSendRequest) (*provider.CardOTPSendResponse, error) {
	b.enter("otp")
	if b.startErr != nil {
		return nil, b.startErr
	}
	return &provider.CardOTPSendResponse{Success: true, ReferenceNumber: "otp-1", Message: "sent"}, nil
}

func (b fakeBank) ValidateCardOTP(_ context.Context, r provider.CardOTPValidateRequest) (*provider.CardOTPValidateResponse, error) {
	if b.startErr != nil {
		return nil, b.startErr
	}
	return &provider.CardOTPValidateResponse{Success: r.OTP == "1234", Message: "checked"}, nil
}

func (b fakeBank) RegisterCard(_ context.Context, r provider.RegisterCardRequest) (*provider.RegisterCardResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.declined {
		return &provider.RegisterCardResponse{Message: "refused"}, nil
	}
	id := "card-" + strconv.Itoa(len(b.cards)+1)
	b.cards[id] = r.MSISDN
	return &provider.RegisterCardResponse{Success: true, ProviderCardID: id, MaskedCardNo: "411111******1111", CardBrand: "VISA"}, nil
}

func (b fakeBank) ListProviderCards(context.Context, provider.ListCardsRequest) (*provider.ListCardsResponse, error) {
	return &provider.ListCardsResponse{Success: true}, nil
}

func (b fakeBank) DeleteProviderCard(_ context.Context, r provider.DeleteCardRequest) (*provider.DeleteCardResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.startErr != nil {
		return nil, b.startErr
	}
	delete(b.cards, r.ProviderCardID)
	return &provider.DeleteCardResponse{Success: true}, nil
}

func (b fakeBank) PayWithSavedCard(_ context.Context, r provider.SavedCardPaymentRequest) (*provider.PaymentResponse, error) {
	return b.charge("savedcard", r.Amount, provider.StatusSuccessful)
}

func (b fakeBank) Create3DPaymentWithSavedCard(ctx context.Context, r provider.SavedCardPaymentRequest) (*provider.PaymentResponse, error) {
	return b.start3D(ctx, provider.CallbackState{TenantID: r.TenantID, OriginalCallback: r.CallbackURL, Amount: r.Amount,
		LogID: r.LogID, Environment: r.Environment, SessionID: r.SessionID})
}
