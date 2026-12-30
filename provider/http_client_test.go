package provider

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func sendTestRequest(ctx context.Context, baseURL string) error {
	return sendTestRequestWithHeaders(ctx, baseURL, nil)
}

func sendTestRequestWithHeaders(ctx context.Context, baseURL string, headers map[string]string) error {
	c := NewProviderHTTPClient(CreateHTTPClientConfig(baseURL, false))
	_, err := c.SendJSON(ctx, &HTTPRequest{Method: "POST", Endpoint: "/pay", Headers: headers, Body: map[string]any{"amount": "100"}})
	return err
}

// closedAddr is an address nothing listens on, so a dial to it is refused like one to a host that is down.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return addr
}

// Without a connection the provider saw nothing, so the outcome is known and the error says so
// (Paycell tpay behind a changed NAT, 2026-12-03).
func TestSendWithoutAConnectionIsUnreachable(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a request reached the server through a failed TLS handshake")
	}))
	defer plain.Close()

	cases := []struct{ name, host, scheme string }{
		{"connection refused", closedAddr(t), "http://"},
		{"TLS handshake fails", strings.TrimPrefix(plain.URL, "http://"), "https://"},
		// .invalid never resolves (RFC 2606).
		{"host does not resolve", "provider.invalid", "https://"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := sendTestRequest(context.Background(), tc.scheme+tc.host)
			if !errors.Is(err, ErrProviderUnreachable) {
				t.Fatalf("err = %v, want ErrProviderUnreachable", err)
			}
			if msg := err.Error(); !strings.Contains(msg, tc.host) || !strings.Contains(msg, "the request was not sent") {
				t.Errorf("err = %q, want the host and that the request was not sent", msg)
			}
			// sovtajyeri keeps polling on "not found"; this error must not read as that.
			if strings.Contains(err.Error(), "not found") {
				t.Errorf("err = %q contains \"not found\"", err)
			}
		})
	}
}

// Once connected the provider may have acted on the request, so a missing answer is not unreachable.
func TestSendWithoutAnAnswerIsNotUnreachable(t *testing.T) {
	release := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer silent.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := sendTestRequest(ctx, silent.URL); err == nil || errors.Is(err, ErrProviderUnreachable) || errors.Is(err, ErrNotSent) {
		t.Fatalf("err = %v, want a failure that is neither ErrProviderUnreachable nor ErrNotSent", err)
	}
}

// A request that failed before any attempt to reach the host did not fail on the network.
func TestSendFailingBeforeAnyAttemptIsNotUnreachable(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name    string
		ctx     context.Context
		headers map[string]string
	}{
		{"context already ended", ended, nil},
		// Some header values come from tenant config (Yapı Kredi merchant and terminal ids).
		{"invalid header value", context.Background(), map[string]string{"X-Merchant-Id": "1\n2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := sendTestRequestWithHeaders(tc.ctx, "http://"+closedAddr(t), tc.headers); !errors.Is(err, ErrNotSent) || errors.Is(err, ErrProviderUnreachable) {
				t.Fatalf("err = %v, want ErrNotSent and not ErrProviderUnreachable", err)
			}
		})
	}
}
