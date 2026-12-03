package provider

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/infra/middle"
)

// leavingCardStub is a wallet that acts on the card and then sees the consumer leave: it ends the
// request context before answering success.
type leavingCardStub struct {
	cardStorageStub
	leave  context.CancelFunc
	cardID string
}

func (c *leavingCardStub) Clone() PaymentProvider { return c }
func (c *leavingCardStub) RegisterCard(context.Context, RegisterCardRequest) (*RegisterCardResponse, error) {
	c.leave()
	return &RegisterCardResponse{Success: true, ProviderCardID: c.cardID}, nil
}
func (c *leavingCardStub) DeleteProviderCard(context.Context, DeleteCardRequest) (*DeleteCardResponse, error) {
	c.leave()
	return &DeleteCardResponse{Success: true}, nil
}

// The wallet has already changed when GoPay writes the saved-card row, so the row must follow it even
// if the consumer's request ended meanwhile.
func TestCardRowFollowsTheWalletAfterTheConsumerLeft(t *testing.T) {
	requireTestDB(t)
	tenantCtx := context.WithValue(context.Background(), middle.TenantIDKey, "1")
	stub := &leavingCardStub{cardID: fmt.Sprintf("card-%d", time.Now().UnixNano())}
	GetProviderCache().Set(1, "paycell", "sandbox", stub)
	t.Cleanup(func() { GetProviderCache().Delete(1, "paycell", "sandbox") })
	s := NewCardService(&recLogger{}, NewSavedCardRepository(config.App().DB.DB), config.NewProviderConfig(), newFakeStore())

	ctx, leave := context.WithCancel(tenantCtx)
	stub.leave = leave
	_, card, err := s.RegisterCard(ctx, "sandbox", "paycell", RegisterCardRequest{MSISDN: "5000000010"})
	if err != nil || card == nil {
		t.Fatalf("register: card %v, err %v; want the row written", card, err)
	}
	t.Cleanup(func() { _, _ = config.App().DB.Exec(`DELETE FROM saved_cards WHERE id = $1`, card.ID) })

	ctx, leave = context.WithCancel(tenantCtx)
	stub.leave = leave
	if err := s.DeleteSavedCard(ctx, "sandbox", "paycell", card.ID); err != nil {
		t.Fatalf("delete: %v; want the row deactivated", err)
	}
	var active bool
	if err := config.App().DB.QueryRow(`SELECT is_active FROM saved_cards WHERE id = $1`, card.ID).Scan(&active); err != nil || active {
		t.Errorf("row active=%v, err %v; want deactivated", active, err)
	}
}
