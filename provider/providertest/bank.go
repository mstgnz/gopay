// Package providertest holds what the provider adapters' tests share: a scripted bank and the answers
// that leave an operation's outcome unknown. Only tests import it.
package providertest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/provider"
)

// Request is one request as the bank received it.
type Request struct {
	Method, Path string
	Query        url.Values
	Header       http.Header
	Body         []byte
}

// JSON decodes the body as an object.
func (r Request) JSON(t *testing.T) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(r.Body, &v); err != nil {
		t.Fatalf("%s %s: body is not a JSON object: %v", r.Method, r.Path, err)
	}
	return v
}

// Form decodes a form body, URL-encoded or multipart, to single values.
func (r Request) Form(t *testing.T) map[string]string {
	t.Helper()
	req := &http.Request{Method: http.MethodPost, Header: r.Header, Body: io.NopCloser(strings.NewReader(string(r.Body)))}
	if err := req.ParseMultipartForm(1 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		t.Fatalf("%s %s: unreadable form: %v", r.Method, r.Path, err)
	}
	form := map[string]string{}
	for key := range req.PostForm {
		form[key] = req.PostForm.Get(key)
	}
	return form
}

type answer struct {
	status int
	body   string
	cut    bool // the request arrives, the answer does not
}

// Bank answers each path with what On set for it, else with what Answer set.
type Bank struct {
	URL string

	mu       sync.Mutex
	byPath   map[string]answer
	any      answer
	requests []Request
}

// NewBank starts a bank that stops with the test. Until told otherwise it answers {}.
func NewBank(t *testing.T) *Bank {
	t.Helper()
	b := &Bank{byPath: map[string]answer{}, any: answer{status: http.StatusOK, body: "{}"}}
	server := httptest.NewServer(b)
	t.Cleanup(server.Close)
	b.URL = server.URL
	return b
}

func (b *Bank) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	b.requests = append(b.requests, Request{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Header: r.Header, Body: body})
	a, ok := b.byPath[r.Method+" "+r.URL.Path]
	if !ok {
		a = b.any
	}
	b.mu.Unlock()
	if a.cut {
		panic(http.ErrAbortHandler)
	}
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

// On sets the 200 answer to one method and path.
func (b *Bank) On(method, path, body string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.byPath[method+" "+path] = answer{status: http.StatusOK, body: body}
}

// Answer sets the 200 answer to every path without its own.
func (b *Bank) Answer(body string) { b.set(answer{status: http.StatusOK, body: body}) }

func (b *Bank) set(a answer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.any = a
}

// Requests returns what the bank has received, oldest first.
func (b *Bank) Requests() []Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Request(nil), b.requests...)
}

// Last returns the newest request.
func (b *Bank) Last(t *testing.T) Request {
	t.Helper()
	all := b.Requests()
	if len(all) == 0 {
		t.Fatal("nothing reached the bank")
	}
	return all[len(all)-1]
}

// Client is a provider HTTP client pointed at the bank.
func (b *Bank) Client() *provider.ProviderHTTPClient {
	return provider.NewProviderHTTPClient(&provider.HTTPClientConfig{BaseURL: b.URL, Timeout: 5 * time.Second})
}

// LostAnswers runs call against a bank that takes the request and never gives a readable answer. The
// money may have moved, so call must fail and must not say that nothing was sent.
func (b *Bank) LostAnswers(t *testing.T, name string, call func() error) {
	t.Helper()
	for how, a := range map[string]answer{
		"HTTP 500":         {status: http.StatusInternalServerError, body: "{}"},
		"unreadable body":  {status: http.StatusOK, body: "<html>"},
		"connection drops": {cut: true},
	} {
		b.set(a)
		before := len(b.Requests())
		err := call()
		switch {
		case len(b.Requests()) == before:
			t.Errorf("%s, %s: nothing reached the bank: %v", name, how, err)
		case err == nil:
			t.Errorf("%s, %s: read as an answer", name, how)
		case errors.Is(err, provider.ErrNotSent), errors.Is(err, provider.ErrProviderUnreachable):
			t.Errorf("%s, %s: a request the bank took is reported as not sent: %v", name, how, err)
		}
	}
}

// NothingSent checks a refusal GoPay makes itself: no request, and ErrNotSent so the guard frees the payment.
func (b *Bank) NothingSent(t *testing.T, name string, call func() error) {
	t.Helper()
	before := len(b.Requests())
	err := call()
	if !errors.Is(err, provider.ErrNotSent) {
		t.Errorf("%s: err = %v, want ErrNotSent", name, err)
	}
	if n := len(b.Requests()) - before; n != 0 {
		t.Errorf("%s: %d requests reached the bank", name, n)
	}
}

// RequireDB skips a test that needs the test database when there is none.
func RequireDB(t *testing.T) {
	t.Helper()
	if os.Getenv("DB_HOST") == "" || !strings.HasSuffix(os.Getenv("DB_NAME"), "_test") {
		t.Skip("needs DB_HOST and a DB_NAME ending in _test")
	}
}

// LogRow writes a payment's log row for tenant 1 into the provider's table and returns the payment id.
func LogRow(t *testing.T, table, request string) string {
	t.Helper()
	RequireDB(t)
	db := config.App().DB
	paymentID := fmt.Sprintf("%s-%d", table, time.Now().UnixNano())
	if _, err := db.Exec(`INSERT INTO `+table+` (tenant_id, request, payment_id, endpoint) VALUES (1, $1::jsonb, $2, '/payment')`, request, paymentID); err != nil {
		t.Fatalf("insert log row: %v", err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(`DELETE FROM `+table+` WHERE tenant_id = 1 AND payment_id = $1`, paymentID); err != nil {
			t.Errorf("delete log row: %v", err)
		}
	})
	return paymentID
}

// PaymentRequest is a complete card payment of 123.45 TRY in 3 instalments for tenant 1.
func PaymentRequest() provider.PaymentRequest {
	return provider.PaymentRequest{
		ID: "order-1", ReferenceID: "order-1", TenantID: 1, Amount: 123.45, Currency: "TRY", Environment: "sandbox",
		InstallmentCount: 3, Description: "two books", ConversationID: "conversation-1",
		CallbackURL: "https://shop.example/return", ClientIP: "203.0.113.7", ClientUserAgent: "test-agent",
		Customer: provider.Customer{
			ID: "customer-1", Name: "Ada", Surname: "Yilmaz", Email: "ada@shop.example", PhoneNumber: "5550001122",
			Address: &provider.Address{Address: "Street 1", City: "Istanbul", Country: "TR", ZipCode: "34000"},
		},
		CardInfo: provider.CardInfo{CardHolderName: "Ada Yilmaz", CardNumber: "4111111111111111", ExpireMonth: "12", ExpireYear: "2030", CVV: "123"},
		Items:    []provider.Item{{ID: "b", Name: "Book", Description: "paper", Category: "Books", Price: 61.73, Quantity: 2}},
	}
}
