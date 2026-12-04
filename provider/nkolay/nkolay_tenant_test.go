package nkolay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/provider"
)

func TestInitializeKeepsTheTenant(t *testing.T) {
	for _, tt := range []struct {
		tenant string
		want   int
	}{{"5", 5}, {"", 0}, {"x", 0}, {"-1", 0}} {
		p := NewProvider().(*NkolayProvider)
		if err := p.Initialize(map[string]string{"environment": "sandbox", provider.TenantIDConfigKey: tt.tenant}); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if p.tenantID != tt.want {
			t.Errorf("tenant %q: tenantID = %d, want %d", tt.tenant, p.tenantID, tt.want)
		}
	}
}

// The clientRefCode and 3D start lookups read the provider's own tenant's rows only.
func TestLookupsReadOnlyTheirTenant(t *testing.T) {
	if os.Getenv("DB_HOST") == "" || !strings.HasSuffix(os.Getenv("DB_NAME"), "_test") {
		t.Skip("needs DB_HOST and a DB_NAME ending in _test")
	}
	referenceCode := fmt.Sprintf("IKSIRPF-T%d", time.Now().UnixNano())
	clientRef := fmt.Sprintf("gopay_%d", time.Now().UnixNano())
	insert := func(paymentID, requestJSON string) {
		t.Helper()
		var id int64
		err := config.App().DB.QueryRow(
			`INSERT INTO nkolay (tenant_id, request, payment_id, endpoint, status) VALUES (1, $1::jsonb, $2, $3, 'failed') RETURNING id`,
			requestJSON, paymentID, provider.Start3DEndpoint,
		).Scan(&id)
		if err != nil {
			t.Fatalf("insert log row: %v", err)
		}
		t.Cleanup(func() {
			if _, err := config.App().DB.Exec(`DELETE FROM nkolay WHERE id = $1`, id); err != nil {
				t.Errorf("delete log row %d: %v", id, err)
			}
		})
	}
	insert(referenceCode, fmt.Sprintf(`{"providerRequest":{"clientRefCode":%q}}`, clientRef))
	insert(clientRef, `{}`)

	withTenant := func(tenant string) *NkolayProvider {
		p := NewProvider().(*NkolayProvider)
		if err := p.Initialize(map[string]string{"environment": "sandbox", provider.TenantIDConfigKey: tenant}); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		return p
	}
	ctx := context.Background()

	if got, err := withTenant("1").clientRefOf(referenceCode); err != nil || got != clientRef {
		t.Errorf("own tenant clientRefCode = %q, %v; want %q", got, err, clientRef)
	}
	if _, err := withTenant("1").threeDStartOf(ctx, clientRef); err != nil {
		t.Errorf("own tenant 3D start: %v", err)
	}
	if _, err := withTenant("2").clientRefOf(referenceCode); !errors.Is(err, provider.ErrLogValueNotFound) {
		t.Errorf("another tenant clientRefCode: err = %v, want ErrLogValueNotFound", err)
	}
	if _, err := withTenant("2").threeDStartOf(ctx, clientRef); !errors.Is(err, provider.ErrLogValueNotFound) {
		t.Errorf("another tenant 3D start: err = %v, want ErrLogValueNotFound", err)
	}
}
