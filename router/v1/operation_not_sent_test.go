package v1

import (
	"context"
	"errors"
	"testing"

	"github.com/mstgnz/gopay/provider"
)

// Every registered provider marks a cancel or refund it refuses itself as not sent, so the refusal
// does not leave the payment locked behind an operation with an unknown outcome.
func TestEveryProviderMarksItsOwnRefusalsAsNotSent(t *testing.T) {
	names := provider.GetAvailableProviders()
	if len(names) < 12 {
		t.Fatalf("walked %d providers, want at least 12", len(names))
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			factory, err := provider.Get(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := factory().CancelPayment(context.Background(), provider.CancelRequest{}); !errors.Is(err, provider.ErrNotSent) {
				t.Errorf("cancel without a payment id: %v, want ErrNotSent", err)
			}
			if _, err := factory().RefundPayment(context.Background(), provider.RefundRequest{}); !errors.Is(err, provider.ErrNotSent) {
				t.Errorf("refund without a payment id: %v, want ErrNotSent", err)
			}
		})
	}
}
