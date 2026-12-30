//go:build integration

package yapikredi

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mstgnz/gopay/provider"
)

// Runs against the Posnet test system. It only works from an IP the bank whitelisted for the
// merchant, so run it on the GoPay server:
//
//	YAPIKREDI_MERCHANT_ID=... YAPIKREDI_TERMINAL_ID=... YAPIKREDI_POSNET_ID=... YAPIKREDI_ENC_KEY=... \
//	go test -tags integration -run TestSandbox -v ./provider/yapikredi/
func sandboxProvider(t *testing.T) *YapiKrediProvider {
	t.Helper()
	conf := map[string]string{
		"merchantId":  os.Getenv("YAPIKREDI_MERCHANT_ID"),
		"terminalId":  os.Getenv("YAPIKREDI_TERMINAL_ID"),
		"posnetId":    os.Getenv("YAPIKREDI_POSNET_ID"),
		"encKey":      os.Getenv("YAPIKREDI_ENC_KEY"),
		"environment": "sandbox",
	}
	for k, v := range conf {
		if v == "" {
			t.Skipf("%s is not set", k)
		}
	}
	p := NewProvider().(*YapiKrediProvider)
	if err := p.Initialize(conf); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	// No database here: callback state and log rows are not written.
	p.storeCallback = func(context.Context, string, provider.CallbackState) (string, error) {
		return "https://gopay.example/v1/callback/yapikredi?state=0", nil
	}
	p.recordLog = nil
	return p
}

// sandboxCard is from the bank's public XML document (section 2.5). Several cards of that list are
// declined with 0082; this one was approved on 2026-12-29.
func sandboxCard() provider.CardInfo {
	return provider.CardInfo{CardHolderName: "TEST KART", CardNumber: "4506349025539513", ExpireMonth: "03", ExpireYear: "29", CVV: "000"}
}

func sandboxSale(ctx context.Context, t *testing.T, p *YapiKrediProvider) string {
	t.Helper()
	sale, err := p.CreatePayment(ctx, provider.PaymentRequest{TenantID: 1, Amount: 1.01, Currency: "TRY", CardInfo: sandboxCard()})
	if err != nil {
		t.Fatalf("CreatePayment: %v", err)
	}
	if sale.Status != provider.StatusSuccessful {
		t.Fatalf("sale status %s %s %s", sale.Status, sale.ErrorCode, sale.Message)
	}
	return sale.PaymentID
}

func assertSandboxStatus(ctx context.Context, t *testing.T, p *YapiKrediProvider, paymentID string, want provider.PaymentStatus) {
	t.Helper()
	got, err := p.GetPaymentStatus(ctx, provider.GetPaymentStatusRequest{PaymentID: paymentID})
	if err != nil {
		t.Fatalf("GetPaymentStatus: %v", err)
	}
	t.Logf("status of %s: %s %+v", paymentID, got.Status, got.ProviderResponse)
	if got.Status != want {
		t.Errorf("status %s, want %s", got.Status, want)
	}
}

func assertSandboxLedger(ctx context.Context, t *testing.T, p *YapiKrediProvider, paymentID string, want provider.RefundLedger) {
	t.Helper()
	got, err := p.RefundLedger(ctx, paymentID, 0)
	if err != nil {
		t.Fatalf("RefundLedger: %v", err)
	}
	if got != want {
		t.Errorf("ledger of %s: %+v, want %+v", paymentID, got, want)
	}
}

func TestSandboxSaleStatusCancel(t *testing.T) {
	p := sandboxProvider(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	id := sandboxSale(ctx, t, p)
	assertSandboxStatus(ctx, t, p, id, provider.StatusSuccessful)

	cancelled, err := p.CancelPayment(ctx, provider.CancelRequest{PaymentID: id})
	if err != nil {
		t.Fatalf("CancelPayment: %v", err)
	}
	if !cancelled.Success || cancelled.Status != provider.StatusCancelled {
		t.Fatalf("cancel: %+v", cancelled)
	}
	assertSandboxStatus(ctx, t, p, id, provider.StatusCancelled)
	assertSandboxLedger(ctx, t, p, id, provider.RefundLedger{Reversed: true})
}

// The test system approves a same-day refund; the live one answers 0411 until its day end.
func TestSandboxSalePartialRefund(t *testing.T) {
	p := sandboxProvider(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Two refunds of one sale, then a whole-lira one, which shows how the bank writes an amount without kuruş.
	for _, refunds := range [][]float64{{0.50, 0.25}, {1.00}} {
		id := sandboxSale(ctx, t, p)
		var total int64
		for _, amount := range refunds {
			refund, err := p.RefundPayment(ctx, provider.RefundRequest{PaymentID: id, RefundAmount: amount, Currency: "TRY"})
			if err != nil {
				t.Fatalf("RefundPayment: %v", err)
			}
			if !refund.Success {
				t.Fatalf("refund: %+v", refund)
			}
			total += provider.MinorUnits(amount)
			assertSandboxLedger(ctx, t, p, id, provider.RefundLedger{RefundedMinor: total})
		}
		assertSandboxStatus(ctx, t, p, id, provider.StatusRefunded)
	}
}

func TestSandbox3DStart(t *testing.T) {
	p := sandboxProvider(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	resp, err := p.Create3DPayment(ctx, provider.PaymentRequest{
		TenantID: 1, Amount: 1.01, Currency: "TRY", CardInfo: sandboxCard(), CallbackURL: "https://example.com/return",
	})
	if err != nil {
		t.Fatalf("Create3DPayment: %v", err)
	}
	if resp.Status != provider.StatusPending || !strings.Contains(resp.HTML, "posnetData") {
		t.Fatalf("3D start: %+v", resp)
	}
	t.Logf("3D start %s ok, form %d bytes", resp.PaymentID, len(resp.HTML))
}
