package akbank

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/provider"
)

func tenantConfig(tenant string) map[string]string {
	return map[string]string{
		"merchantSafeId":           "2025100217305644994AAC1BF57EC29B",
		"terminalSafeId":           "202510021730564616275A2A52298FCF",
		"secretKey":                "323032353130303231373330353634343135315f763737353873315f3176383731723331723572377367315f333572386733383132377431315f377267313532",
		"environment":              "sandbox",
		provider.TenantIDConfigKey: tenant,
	}
}

func TestInitializeKeepsTheTenant(t *testing.T) {
	for _, tt := range []struct {
		tenant string
		want   int
	}{{"5", 5}, {"", 0}, {"x", 0}, {"-1", 0}} {
		p := NewProvider().(*AkbankProvider)
		if err := p.Initialize(tenantConfig(tt.tenant)); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if p.tenantID != tt.want {
			t.Errorf("tenant %q: tenantID = %d, want %d", tt.tenant, p.tenantID, tt.want)
		}
	}
}

// Cancel and refund read the original order from the provider's own tenant's log rows only: another
// tenant's payment is not found and nothing reaches the bank.
func TestCancelRefund_ReadOnlyTheirTenantsLog(t *testing.T) {
	if os.Getenv("DB_HOST") == "" || !strings.HasSuffix(os.Getenv("DB_NAME"), "_test") {
		t.Skip("needs DB_HOST and a DB_NAME ending in _test")
	}
	paymentID := fmt.Sprintf("tenant-akbank-%d", time.Now().UnixNano())
	var id int64
	err := config.App().DB.QueryRow(
		`INSERT INTO akbank (tenant_id, request, payment_id, endpoint) VALUES (1, $1::jsonb, $2, '/payment') RETURNING id`,
		`{"orderId":"O-1"}`, paymentID,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert log row: %v", err)
	}
	t.Cleanup(func() {
		if _, err := config.App().DB.Exec(`DELETE FROM akbank WHERE id = $1`, id); err != nil {
			t.Errorf("delete log row %d: %v", id, err)
		}
	})

	var sent atomic.Int32
	bank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sent.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(bank.Close)
	withTenant := func(tenant string) *AkbankProvider {
		p := NewProvider().(*AkbankProvider)
		if err := p.Initialize(tenantConfig(tenant)); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		p.baseURL = bank.URL
		return p
	}

	ctx := context.Background()
	other := withTenant("2")
	if _, err := other.CancelPayment(ctx, provider.CancelRequest{PaymentID: paymentID}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("another tenant's cancel: err = %v, want not found", err)
	}
	if _, err := other.RefundPayment(ctx, provider.RefundRequest{PaymentID: paymentID, RefundAmount: 1}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("another tenant's refund: err = %v, want not found", err)
	}
	if n := sent.Load(); n != 0 {
		t.Fatalf("%d requests reached the bank for another tenant's payment", n)
	}

	_, _ = withTenant("1").CancelPayment(ctx, provider.CancelRequest{PaymentID: paymentID})
	if sent.Load() == 0 {
		t.Error("the owning tenant's cancel did not reach the bank; the lookup did not find its own row")
	}
}
