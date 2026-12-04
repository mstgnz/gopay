package paycell

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/provider"
)

func tenantConfig(tenant string) map[string]string {
	return map[string]string{
		"username":                 "test-user",
		"password":                 "test-password",
		"merchantId":               "9998",
		"secureCode":               "PAYCELL12345",
		"environment":              "sandbox",
		provider.TenantIDConfigKey: tenant,
	}
}

func TestInitializeKeepsTheTenant(t *testing.T) {
	for _, tt := range []struct {
		tenant string
		want   int
	}{{"5", 5}, {"", 0}, {"x", 0}, {"-1", 0}} {
		p := NewProvider().(*PaycellProvider)
		if err := p.Initialize(tenantConfig(tt.tenant)); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if p.tenantID != tt.want {
			t.Errorf("tenant %q: tenantID = %d, want %d", tt.tenant, p.tenantID, tt.want)
		}
	}
}

// The database reader a provider uses reads its own tenant's rows only.
func TestLogReaderReadsOnlyItsTenant(t *testing.T) {
	if os.Getenv("DB_HOST") == "" || !strings.HasSuffix(os.Getenv("DB_NAME"), "_test") {
		t.Skip("needs DB_HOST and a DB_NAME ending in _test")
	}
	paymentID := fmt.Sprintf("tenant-paycell-%d", time.Now().UnixNano())
	var id int64
	err := config.App().DB.QueryRow(
		`INSERT INTO paycell (tenant_id, request, payment_id, endpoint) VALUES (1, $1::jsonb, $2, $3) RETURNING id`,
		`{"providerProvisionRequest":{"referenceNumber":"R-1"}}`, paymentID, provider.Start3DEndpoint,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert log row: %v", err)
	}
	t.Cleanup(func() {
		if _, err := config.App().DB.Exec(`DELETE FROM paycell WHERE id = $1`, id); err != nil {
			t.Errorf("delete log row %d: %v", id, err)
		}
	})

	reader := func(tenant string) paymentLogReader {
		p := NewProvider().(*PaycellProvider)
		if err := p.Initialize(tenantConfig(tenant)); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		return p.logs()
	}
	if got, err := reader("1").nested(paymentID, "providerProvisionRequest", "referenceNumber"); err != nil || got != "R-1" {
		t.Errorf("own tenant: %q, %v; want R-1", got, err)
	}
	if _, err := reader("2").nested(paymentID, "providerProvisionRequest", "referenceNumber"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("another tenant: err = %v, want not found", err)
	}
	if _, err := reader("2").callbackPhase(context.Background(), paymentID); err != nil {
		t.Errorf("another tenant's callback phase: %v", err)
	}
}
