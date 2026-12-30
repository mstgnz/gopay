package nkolay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mstgnz/gopay/provider"
)

// docSxCancel is the "sx iptal" of public test merchant 273 (paynkolay.com.tr/entegrasyon index page).
const docSxCancel = "118591467|W8a1JLU8A5Cw+HfadVcO6HiR/GGGxr0NkWr2OGythr8fo0YWdw70cvnI6oKMqvzra3Qu+Wa5u0NRil9gRdJmjocVNd4XciDwfD9+pkVqDErw7/pVZfpcSO+GePg+ZvcqFbOO5A==|yDUZaCk6rsoHZJWI3d471A/+TJA7C81X"

// saleRow is a PaymentList SALES row with the fields a cancel or refund reads.
func saleRow(referenceCode, clientRefCode, status, trxDate, amount string) string {
	return fmt.Sprintf(`{"REFERENCE_CODE":%q,"CLIENT_REFERENCE_CODE":%q,"TRANSACTION_TYPE":"SALES","STATUS":%q,`+
		`"CARD_NUMBER":"428220******8015","TRANSACTION_AMOUNT":%q,"AUTHORIZATION_AMOUNT":%q,"TRX_DATE":%q}`,
		referenceCode, clientRefCode, status, amount, amount, trxDate)
}

// opServer serves PaymentList and CancelRefundPayment and records what reached each.
type opServer struct {
	mu        sync.Mutex
	listCalls int
	sent      []url.Values
	logged    map[string]map[string]any
	loggedIDs []int64
	// loggedFirst says, per CancelRefundPayment call, whether its request was already on the log row.
	loggedFirst []bool
}

func (s *opServer) sentForms() []url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]url.Values(nil), s.sent...)
}

func (s *opServer) listed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listCalls
}

func (s *opServer) log(key string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logged[key]
}

// newOperationProvider wires a provider to a server answering PaymentList with list and
// CancelRefundPayment with op.
func newOperationProvider(t *testing.T, list func() (int, string), op func(url.Values) (int, string), lookup func(string) (string, error)) (*NkolayProvider, *opServer) {
	t.Helper()
	s := &opServer{logged: map[string]map[string]any{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		var code int
		var body string
		switch r.URL.Path {
		case endpointPaymentList:
			s.mu.Lock()
			s.listCalls++
			s.mu.Unlock()
			code, body = list()
		case endpointCancelRefund:
			s.mu.Lock()
			s.sent = append(s.sent, r.PostForm)
			s.loggedFirst = append(s.loggedFirst, s.logged["providerCancelRefundRequest"] != nil)
			s.mu.Unlock()
			code, body = op(r.PostForm)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			code = http.StatusNotFound
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)

	p := &NkolayProvider{
		sxList:          docSxList,
		sxCancel:        docSxCancel,
		secretKey:       docSecretKey,
		baseURL:         server.URL,
		clientRefLookup: lookup,
		httpClient: provider.NewProviderHTTPClient(&provider.HTTPClientConfig{
			BaseURL: server.URL,
			Timeout: 5 * time.Second,
		}),
		logWriter: func(key string, payload map[string]any, logID int64) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.logged[key] = payload
			s.loggedIDs = append(s.loggedIDs, logID)
		},
	}
	return p, s
}

func answering(code int, body string) func() (int, string) {
	return func() (int, string) { return code, body }
}

func opAnswering(code int, body string) func(url.Values) (int, string) {
	return func(url.Values) (int, string) { return code, body }
}

// recentClientRef is a clientRefCode of a payment started two hours ago.
func recentClientRef() string {
	return fmt.Sprintf("gopay_%d", time.Now().Add(-2*time.Hour).UnixNano())
}

// wantForm checks a CancelRefundPayment form field by field, the hash written out independently.
func wantForm(t *testing.T, form url.Values, operationType, amount, trxDate string) {
	t.Helper()
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"amount", "hashDatav2", "referenceCode", "sx", "trxDate", "type"}; !slices.Equal(keys, want) {
		t.Errorf("form fields %v, want %v", keys, want)
	}
	if form.Get("sx") != docSxCancel {
		t.Error("the cancel sx must be sent, not the sale or list sx")
	}
	if form.Get("referenceCode") != "IKSIRPF1" || form.Get("type") != operationType ||
		form.Get("amount") != amount || form.Get("trxDate") != trxDate {
		t.Errorf("referenceCode %q type %q amount %q trxDate %q, want IKSIRPF1 %s %s %s",
			form.Get("referenceCode"), form.Get("type"), form.Get("amount"), form.Get("trxDate"), operationType, amount, trxDate)
	}
	// Field order of the 04-hash-request.php samples: sx|referenceCode|type|amount|trxDate|merchantSecretKey.
	wantHash := sha512Base64(docSxCancel + "|IKSIRPF1|" + operationType + "|" + amount + "|" + trxDate + "|" + docSecretKey)
	if form.Get("hashDatav2") != wantHash {
		t.Errorf("hashDatav2 = %q, want %q", form.Get("hashDatav2"), wantHash)
	}
}

func TestCancelPayment_SendsDocumentedRequest(t *testing.T) {
	clientRef := recentClientRef()
	p, s := newOperationProvider(t,
		answering(http.StatusOK, listAnswer(saleRow("IKSIRPF1", clientRef, "SUCCESS", "28.07.2026 10:16:13", "870.00"))),
		opAnswering(http.StatusOK, `{"responseCode":"2","responseData":"İptal başarılı","referenceCode":"IKSIRPF9"}`),
		lookupReturning(clientRef))

	resp, err := p.CancelPayment(context.Background(), provider.CancelRequest{PaymentID: "IKSIRPF1", LogID: 41})
	if err != nil {
		t.Fatalf("CancelPayment: %v", err)
	}

	sent := s.sentForms()
	if len(sent) != 1 {
		t.Fatalf("CancelRefundPayment called %d times, want 1", len(sent))
	}
	// A cancel sends the sale amount, in the form the sale sent it.
	wantForm(t, sent[0], "cancel", "870.00", "2026.07.28")

	if !resp.Success || resp.Status != provider.StatusCancelled {
		t.Errorf("success %v status %s, want true/cancelled", resp.Success, resp.Status)
	}
	if resp.PaymentID != "IKSIRPF1" || resp.TransactionID != "IKSIRPF9" || resp.Amount != 870 || resp.Message != "İptal başarılı" {
		t.Errorf("paymentId %q transactionId %q amount %v message %q", resp.PaymentID, resp.TransactionID, resp.Amount, resp.Message)
	}

	if got := s.log("providerCancelRefundRequest"); got["type"] != "cancel" || got["trxDate"] != "2026.07.28" {
		t.Errorf("logged request %v", got)
	}
	// Logged before the call, so the row shows what was sent even when the answer never comes.
	s.mu.Lock()
	if len(s.loggedFirst) != 1 || !s.loggedFirst[0] {
		t.Errorf("request logged before the call: %v", s.loggedFirst)
	}
	s.mu.Unlock()
	if got := s.log("providerCancelRefundResponse"); got["responseCode"] != "2" {
		t.Errorf("logged response %v", got)
	}
	// The clientRefCode lookup reads providerRequest from every row of the payment.
	if s.log("providerRequest") != nil {
		t.Error("the operation row must not carry a providerRequest")
	}
	for _, id := range s.loggedIDs {
		if id != 41 {
			t.Errorf("written to log row %d, want the operation's row 41", id)
		}
	}
}

func TestRefundPayment_SendsDocumentedRequest(t *testing.T) {
	tests := []struct {
		name       string
		amount     float64
		wantAmount string
		wantValue  float64
	}{
		{"partial amount", 300.5, "300.50", 300.5},
		{"rounded to the kuruş the guard records", 19.999, "20.00", 20},
		{"float noise", 0.29, "0.29", 0.29},
		{"one kuruş", 0.01, "0.01", 0.01},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientRef := recentClientRef()
			p, s := newOperationProvider(t,
				answering(http.StatusOK, listAnswer(saleRow("IKSIRPF1", clientRef, "SUCCESS", "28.07.2026 10:16:13", "870.00"))),
				opAnswering(http.StatusOK, `{"RESPONSE_CODE":"2","REFERENCE_CODE":"IKSIRPF9"}`),
				lookupReturning(clientRef))

			resp, err := p.RefundPayment(context.Background(), provider.RefundRequest{PaymentID: "IKSIRPF1", RefundAmount: tt.amount})
			if err != nil {
				t.Fatalf("RefundPayment: %v", err)
			}
			sent := s.sentForms()
			if len(sent) != 1 {
				t.Fatalf("CancelRefundPayment called %d times, want 1", len(sent))
			}
			wantForm(t, sent[0], "refund", tt.wantAmount, "2026.07.28")

			// The answer carries the amount sent, not the one asked for.
			if !resp.Success || resp.Status != "refunded" || resp.RefundID != "IKSIRPF9" || resp.RefundAmount != tt.wantValue {
				t.Errorf("success %v status %q refundId %q amount %v", resp.Success, resp.Status, resp.RefundID, resp.RefundAmount)
			}
		})
	}
}

func TestCancelRefund_TrxDateIsTheListedDay(t *testing.T) {
	// Five past midnight in Turkey is still 31 July in UTC; Nkolay's own day is what counts.
	clientRef := recentClientRef()
	p, s := newOperationProvider(t,
		answering(http.StatusOK, listAnswer(saleRow("IKSIRPF1", clientRef, "SUCCESS", "01.08.2026 00:05:00", "10.00"))),
		opAnswering(http.StatusOK, `{"responseCode":"2"}`),
		lookupReturning(clientRef))

	if _, err := p.CancelPayment(context.Background(), provider.CancelRequest{PaymentID: "IKSIRPF1"}); err != nil {
		t.Fatalf("CancelPayment: %v", err)
	}
	if got := s.sentForms()[0].Get("trxDate"); got != "2026.08.01" {
		t.Errorf("trxDate %q, want 2026.08.01", got)
	}
}

func TestCancelRefund_SaleWithEarlierOperationsIsStillTargeted(t *testing.T) {
	// Whether a second cancel or refund is allowed is Nkolay's to answer; GoPay finds the sale either way.
	clientRef := recentClientRef()
	p, s := newOperationProvider(t,
		answering(http.StatusOK, listAnswer(
			saleRow("IKSIRPF1", clientRef, "SUCCESS", "28.07.2026 10:16:13", "870.00"),
			listRow("IKSIRPF9", clientRef, "REFUND", "SUCCESS"),
		)),
		opAnswering(http.StatusOK, `{"responseCode":"0","errorMessage":"Tutar asildi"}`),
		lookupReturning(clientRef))

	resp, err := p.RefundPayment(context.Background(), provider.RefundRequest{PaymentID: "IKSIRPF1", RefundAmount: 100})
	if err != nil {
		t.Fatalf("RefundPayment: %v", err)
	}
	if len(s.sentForms()) != 1 || resp.Success {
		t.Errorf("sent %d, success %v; want the refund sent and Nkolay's refusal returned", len(s.sentForms()), resp.Success)
	}
}

func TestCancelRefund_Verdict(t *testing.T) {
	const (
		ok = iota
		refused
		unknown
	)
	tests := []struct {
		name        string
		code        int
		answer      string
		want        int
		wantErrCode string
		wantMessage string
	}{
		{name: "documented responseCode", answer: `{"responseCode":"2"}`, want: ok},
		{name: "numeric RESPONSE_CODE", answer: `{"RESPONSE_CODE":2}`, want: ok},
		{name: "wrapped in result", answer: `{"id":"","result":{"RESPONSE_CODE":"2","RESPONSE_DATA":"Başarılı"}}`, want: ok, wantMessage: "Başarılı"},
		{name: "result as a JSON string", answer: `{"result":"{\"RESPONSE_CODE\":\"2\"}"}`, want: ok},
		{name: "whole body as a JSON string", answer: jsonString(`{"RESPONSE_CODE":"2"}`), want: ok},
		{name: "refused with an error code", answer: `{"RESPONSE_CODE":"0","ERROR_CODE":"VPS-1001","ERROR_MESSAGE":"Islem iptal edilemedi"}`,
			want: refused, wantErrCode: "VPS-1001", wantMessage: "Islem iptal edilemedi"},
		{name: "hash rejected", answer: hashErrorAnswer, want: refused, wantErrCode: "9", wantMessage: "API : hashData error"},
		{name: "SUCCESS in the text is not a code", answer: `{"RESPONSE_CODE":"0","RESPONSE_DATA":"SUCCESS"}`, want: refused, wantErrCode: "0"},
		{name: "SUCCESS without a code", answer: `{"STATUS":"SUCCESS"}`, want: unknown},
		{name: "HTML", answer: `<html>SUCCESS</html>`, want: unknown},
		{name: "empty body", answer: ``, want: unknown},
		{name: "JSON string that is no object", answer: `"SUCCESS"`, want: unknown},
		{name: "null result", answer: `{"result":null}`, want: unknown},
		{name: "unreadable result string", answer: `{"result":"maintenance"}`, want: unknown},
		{name: "HTTP failure", code: http.StatusBadGateway, answer: `{"responseCode":"2"}`, want: unknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code := tt.code
			if code == 0 {
				code = http.StatusOK
			}
			clientRef := recentClientRef()
			newProvider := func() (*NkolayProvider, *opServer) {
				return newOperationProvider(t,
					answering(http.StatusOK, listAnswer(saleRow("IKSIRPF1", clientRef, "SUCCESS", "28.07.2026 10:16:13", "870.00"))),
					opAnswering(code, tt.answer),
					lookupReturning(clientRef))
			}

			cancelProvider, cancelServer := newProvider()
			refundProvider, refundServer := newProvider()
			cancel, cancelErr := cancelProvider.CancelPayment(context.Background(), provider.CancelRequest{PaymentID: "IKSIRPF1"})
			refund, refundErr := refundProvider.RefundPayment(context.Background(), provider.RefundRequest{PaymentID: "IKSIRPF1", RefundAmount: 10})
			if n, m := len(cancelServer.sentForms()), len(refundServer.sentForms()); n != 1 || m != 1 {
				t.Fatalf("CancelRefundPayment called %d / %d times, want once each", n, m)
			}

			if tt.want == unknown {
				// Sent and unanswered: an error, and one that does not claim nothing was sent.
				for op, err := range map[string]error{"cancel": cancelErr, "refund": refundErr} {
					if err == nil || errors.Is(err, provider.ErrNotSent) || errors.Is(err, provider.ErrProviderUnreachable) || strings.Contains(err.Error(), "not sent") {
						t.Errorf("%s: an answer without a verdict must be an error that does not say not sent, got %v", op, err)
					}
				}
				if cancel != nil || refund != nil {
					t.Errorf("no response alongside the error: cancel %v, refund %v", cancel, refund)
				}
				return
			}
			if cancelErr != nil || refundErr != nil {
				t.Fatalf("cancel error %v, refund error %v", cancelErr, refundErr)
			}
			// Declined frees the payment for the next operation, so only an answered refusal sets it.
			if refusal := tt.want == refused; cancel.Declined != refusal || refund.Declined != refusal {
				t.Errorf("declined: cancel %v, refund %v, want %v", cancel.Declined, refund.Declined, refusal)
			}

			if tt.want == ok {
				if !cancel.Success || cancel.Status != provider.StatusCancelled || cancel.ErrorCode != "" {
					t.Errorf("cancel success %v status %s errorCode %q", cancel.Success, cancel.Status, cancel.ErrorCode)
				}
				if !refund.Success || refund.Status != "refunded" || refund.ErrorCode != "" {
					t.Errorf("refund success %v status %q errorCode %q", refund.Success, refund.Status, refund.ErrorCode)
				}
			} else {
				// A refusal never reads as done: the cancel stays failed, not cancelled.
				if cancel.Success || cancel.Status != provider.StatusFailed || cancel.ErrorCode != tt.wantErrCode {
					t.Errorf("cancel success %v status %s errorCode %q, want false/failed/%s", cancel.Success, cancel.Status, cancel.ErrorCode, tt.wantErrCode)
				}
				if refund.Success || refund.Status != "failed" || refund.ErrorCode != tt.wantErrCode {
					t.Errorf("refund success %v status %q errorCode %q, want false/failed/%s", refund.Success, refund.Status, refund.ErrorCode, tt.wantErrCode)
				}
			}
			if tt.wantMessage != "" && (!strings.Contains(cancel.Message, tt.wantMessage) || !strings.Contains(refund.Message, tt.wantMessage)) {
				t.Errorf("messages %q / %q, want %q", cancel.Message, refund.Message, tt.wantMessage)
			}
			if cancel.Message == "" || refund.Message == "" {
				t.Error("a verdict always carries a message")
			}
		})
	}
}

func TestCancelRefund_NothingSentWithoutASuccessfulSale(t *testing.T) {
	clientRef := recentClientRef()
	sale := func(status, trxDate, amount string) string {
		return listAnswer(saleRow("IKSIRPF1", clientRef, status, trxDate, amount))
	}
	tests := []struct {
		name    string
		code    int
		list    string
		lookup  func(string) (string, error)
		wantErr string
	}{
		{name: "no record", list: noRecordAnswer, wantErr: "Listelenecek kayıt bulunamadı"},
		{name: "sale failed", list: sale("ERROR", "28.07.2026 10:16:13", "870.00"), wantErr: "no successful sale"},
		{name: "sale never completed", list: sale("NEW", "28.07.2026 10:16:13", "870.00"), wantErr: "no successful sale"},
		// A cancel turns the sale's row into CANCEL (sandbox, 2026-12-03); nothing is left to cancel or refund.
		{name: "already cancelled", list: listAnswer(listRow("IKSIRPF1", clientRef, "CANCEL", "SUCCESS")), wantErr: "already cancelled"},
		{name: "cancelled in a separate row", list: listAnswer(
			saleRow("IKSIRPF1", clientRef, "SUCCESS", "28.07.2026 10:16:13", "870.00"),
			listRow("IKSIRPF9", clientRef, "CANCEL", "SUCCESS"),
		), wantErr: "already cancelled"},
		{name: "only another payment's sale", list: listAnswer(saleRow("IKSIRPF2", clientRef, "SUCCESS", "28.07.2026 10:16:13", "870.00")), wantErr: errPaymentNotListed.Error()},
		{name: "TRX_DATE missing", list: sale("SUCCESS", "", "870.00"), wantErr: "TRX_DATE"},
		{name: "TRX_DATE without a time", list: sale("SUCCESS", "28.07.2026", "870.00"), wantErr: "TRX_DATE"},
		{name: "amount missing", list: sale("SUCCESS", "28.07.2026 10:16:13", ""), wantErr: "TRANSACTION_AMOUNT"},
		{name: "amount zero", list: sale("SUCCESS", "28.07.2026 10:16:13", "0.00"), wantErr: "TRANSACTION_AMOUNT"},
		{name: "amount with a decimal comma", list: sale("SUCCESS", "28.07.2026 10:16:13", "870,00"), wantErr: "TRANSACTION_AMOUNT"},
		{name: "list hash rejected", list: hashErrorAnswer, wantErr: "hashData error"},
		{name: "list unreachable", code: http.StatusBadGateway, list: "bad gateway", wantErr: "HTTP error 502"},
		{name: "clientRefCode not recorded", list: sale("SUCCESS", "28.07.2026 10:16:13", "870.00"),
			lookup: func(string) (string, error) { return "", fmt.Errorf("nested key %w", provider.ErrLogValueNotFound) }, wantErr: "no clientRefCode recorded"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code := tt.code
			if code == 0 {
				code = http.StatusOK
			}
			lookup := tt.lookup
			if lookup == nil {
				lookup = lookupReturning(clientRef)
			}
			p, s := newOperationProvider(t, answering(code, tt.list), opAnswering(http.StatusOK, `{"responseCode":"2"}`), lookup)

			_, cancelErr := p.CancelPayment(context.Background(), provider.CancelRequest{PaymentID: "IKSIRPF1"})
			_, refundErr := p.RefundPayment(context.Background(), provider.RefundRequest{PaymentID: "IKSIRPF1", RefundAmount: 10})
			for op, err := range map[string]error{"cancel": cancelErr, "refund": refundErr} {
				if !errors.Is(err, provider.ErrNotSent) || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "not sent") {
					t.Errorf("%s error %v, want a not-sent error mentioning %q", op, err, tt.wantErr)
				}
			}
			if n := len(s.sentForms()); n != 0 {
				t.Errorf("CancelRefundPayment called %d times, want 0", n)
			}
		})
	}
}

func TestCancelRefund_RefusedBeforeAnyCall(t *testing.T) {
	clientRef := recentClientRef()
	tests := []struct {
		name string
		run  func(p *NkolayProvider) error
	}{
		{"cancel of a start Nkolay never took", func(p *NkolayProvider) error {
			_, err := p.CancelPayment(context.Background(), provider.CancelRequest{PaymentID: clientRef})
			return err
		}},
		{"refund of a start Nkolay never took", func(p *NkolayProvider) error {
			_, err := p.RefundPayment(context.Background(), provider.RefundRequest{PaymentID: clientRef, RefundAmount: 10})
			return err
		}},
		{"refund of zero", func(p *NkolayProvider) error {
			_, err := p.RefundPayment(context.Background(), provider.RefundRequest{PaymentID: "IKSIRPF1"})
			return err
		}},
		{"refund under one kuruş", func(p *NkolayProvider) error {
			_, err := p.RefundPayment(context.Background(), provider.RefundRequest{PaymentID: "IKSIRPF1", RefundAmount: 0.004})
			return err
		}},
		{"refund without a payment id", func(p *NkolayProvider) error {
			_, err := p.RefundPayment(context.Background(), provider.RefundRequest{RefundAmount: 10})
			return err
		}},
		{"cancel without a payment id", func(p *NkolayProvider) error {
			_, err := p.CancelPayment(context.Background(), provider.CancelRequest{})
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, s := newOperationProvider(t,
				answering(http.StatusOK, listAnswer(saleRow("IKSIRPF1", clientRef, "SUCCESS", "28.07.2026 10:16:13", "870.00"))),
				opAnswering(http.StatusOK, `{"responseCode":"2"}`),
				lookupReturning(clientRef))
			if err := tt.run(p); !errors.Is(err, provider.ErrNotSent) {
				t.Fatalf("error %v, want ErrNotSent", err)
			}
			if s.listed() != 0 || len(s.sentForms()) != 0 {
				t.Errorf("Nkolay was called: list %d, cancel/refund %d", s.listed(), len(s.sentForms()))
			}
		})
	}
}

func TestCancelRefund_UnreadableAnswerIsLogged(t *testing.T) {
	tests := []struct {
		name, body, want string
	}{
		{"short body kept whole", "<html>maintenance</html>", "<html>maintenance</html>"},
		{"long body cut", strings.Repeat("x", maxLoggedBody+10), strings.Repeat("x", maxLoggedBody)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientRef := recentClientRef()
			p, s := newOperationProvider(t,
				answering(http.StatusOK, listAnswer(saleRow("IKSIRPF1", clientRef, "SUCCESS", "28.07.2026 10:16:13", "870.00"))),
				opAnswering(http.StatusOK, tt.body),
				lookupReturning(clientRef))

			if _, err := p.CancelPayment(context.Background(), provider.CancelRequest{PaymentID: "IKSIRPF1"}); err == nil {
				t.Fatal("expected an error")
			}
			if got := s.log("providerCancelRefundResponse")["body"]; got != tt.want {
				t.Errorf("logged body of %d bytes, want %d", len(fmt.Sprint(got)), len(tt.want))
			}
		})
	}
}

// TestIntegration_CancelRefundSandbox sends a cancel or a refund for a sale completed on the Nkolay
// sandbox with the public test merchant, then prints Nkolay's answer and the PaymentList rows after it
// (list only prints the rows):
//
//	NKOLAY_SANDBOX_OPERATION=cancel|refund|list NKOLAY_SANDBOX_CLIENT_REF=... NKOLAY_SANDBOX_REFERENCE_CODE=IKSIRPF... \
//	NKOLAY_SANDBOX_REFUND_AMOUNT=3.00 go test -run CancelRefundSandbox -v ./provider/nkolay/
func TestIntegration_CancelRefundSandbox(t *testing.T) {
	operation := os.Getenv("NKOLAY_SANDBOX_OPERATION")
	clientRef, referenceCode := os.Getenv("NKOLAY_SANDBOX_CLIENT_REF"), os.Getenv("NKOLAY_SANDBOX_REFERENCE_CODE")
	if operation == "" || clientRef == "" || referenceCode == "" {
		t.Skip("set NKOLAY_SANDBOX_OPERATION, NKOLAY_SANDBOX_CLIENT_REF and NKOLAY_SANDBOX_REFERENCE_CODE for a completed sandbox sale")
	}
	p := NewProvider().(*NkolayProvider)
	if err := p.Initialize(map[string]string{"sxList": docSxList, "sxCancel": docSxCancel, "secretKey": docSecretKey, "environment": "sandbox"}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	p.clientRefLookup = lookupReturning(clientRef)
	p.logWriter = func(key string, payload map[string]any, _ int64) {
		if key == "providerCancelRefundResponse" {
			b, _ := json.Marshal(payload)
			t.Logf("Nkolay answered: %s", b)
		}
	}

	ctx := context.Background()
	switch operation {
	case "cancel":
		resp, err := p.CancelPayment(ctx, provider.CancelRequest{PaymentID: referenceCode})
		if err != nil {
			t.Fatalf("CancelPayment: %v", err)
		}
		t.Logf("cancel: success %v status %s errorCode %q message %q", resp.Success, resp.Status, resp.ErrorCode, resp.Message)
	case "refund":
		amount, err := strconv.ParseFloat(os.Getenv("NKOLAY_SANDBOX_REFUND_AMOUNT"), 64)
		if err != nil {
			t.Fatalf("NKOLAY_SANDBOX_REFUND_AMOUNT: %v", err)
		}
		resp, err := p.RefundPayment(ctx, provider.RefundRequest{PaymentID: referenceCode, RefundAmount: amount})
		if err != nil {
			t.Fatalf("RefundPayment: %v", err)
		}
		t.Logf("refund: success %v status %q refundId %q errorCode %q message %q", resp.Success, resp.Status, resp.RefundID, resp.ErrorCode, resp.Message)
	case "list":
		// Only the PaymentList rows below.
	default:
		t.Fatalf("NKOLAY_SANDBOX_OPERATION %q, want cancel, refund or list", operation)
	}

	items, err := p.queryPaymentList(ctx, clientRef, time.Now())
	if err != nil {
		t.Fatalf("PaymentList after the operation: %v", err)
	}
	for _, it := range items {
		t.Logf("listed: type %s status %s reference %s clientRef %s amount %s date %s",
			it.transactionType, it.status, it.referenceCode, it.clientRefCode, it.transactionAmount, it.trxDate)
	}
}
