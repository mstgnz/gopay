package providertest

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/infra/middle"
	"github.com/mstgnz/gopay/provider"
)

// SaleState is how far a sale got at the bank.
type SaleState int

const (
	SaleOpen     SaleState = iota // the payer is still on the 3D page
	SaleDeclined                  // the bank or the 3D page said no
	SalePaid
	SaleCancelled
)

// Sale is one payment as the bank's own record holds it.
type Sale struct {
	PaymentID string
	State     SaleState
	Amount    float64
	Refunds   []float64
	Page      string // the 3D page GoPay answered, if any
}

// ContractBank is one adapter in front of a scripted bank. The adapter reads GoPay's real log rows and
// callback states; only the bank is scripted.
type ContractBank struct {
	Adapter provider.PaymentProvider
	// Start scripts the answer to the next payment start.
	Start func(use3D, approved bool)
	// Return scripts the bank's verdict on a 3D payment. It returns a text holding the callback URL GoPay
	// gave the bank, and the form the payer's browser posts there.
	Return func(sale Sale, approved bool) (callback string, form map[string]string)
	// Record sets what the bank answers when asked about the sale.
	Record func(sale Sale)
	// Operation scripts the answer to the next cancel or refund.
	Operation func(approved bool)
	// StartUnsure scripts an answer to the next non-3D start that does not say whether the card was charged.
	StartUnsure func()
	// RefuseInquiry makes the bank refuse the question about the sale, until the next Record.
	RefuseInquiry func()
}

var callbackState = regexp.MustCompile(`[?&;]state=([0-9A-Za-z_-]+)`)

const (
	contractEnv    = "sandbox"
	contractAmount = 100.5
)

// contractAnswer is what a consumer may rely on, whichever provider answered.
type contractAnswer map[string]any

// contractRun drives one provider through the scenarios.
type contractRun struct {
	t        *testing.T
	name     string
	tenant   int
	ctx      context.Context
	payments *provider.PaymentService
	bank     ContractBank
}

// RunContract runs the scenarios every provider answers with the same keys and values. It uses the real
// service over the test database, with a tenant of its own.
func RunContract(t *testing.T, name string, newBank func(t *testing.T, tenantID int) ContractBank) {
	RequireDB(t)
	tenant := newTenant(t, name)
	db := config.App().DB
	run := &contractRun{
		t: t, name: name, tenant: tenant,
		ctx:      context.WithValue(context.Background(), middle.TenantIDKey, strconv.Itoa(tenant)),
		payments: provider.NewPaymentService(provider.NewDBPaymentLogger(db), provider.NewPaymentStore(db.DB)),
		bank:     newBank(t, tenant),
	}
	cache := provider.GetProviderCache()
	cache.Set(tenant, name, contractEnv, run.bank.Adapter)
	t.Cleanup(func() { cache.Delete(tenant, name, contractEnv) })

	paid := contractAnswer{"success": true, "status": "successful", "amount": contractAmount, "currency": "TRY"}
	declined := contractAnswer{"success": false, "status": "failed", "amount": contractAmount, "currency": "TRY", "resultCode": "DECLINED"}
	cancelled := contractAnswer{"success": true, "status": "cancelled", "amount": contractAmount, "currency": "TRY"}
	refused := declined
	unsure := contractAnswer{"success": false, "status": "pending", "amount": contractAmount, "currency": "TRY", "resultCode": "UNKNOWN"}

	for _, scenario := range []struct {
		name string
		run  func(r *contractRun)
	}{
		{"paid", func(r *contractRun) {
			sale := r.start(false, true, paid)
			r.status(sale, paid, "successful")
		}},
		{"declined", func(r *contractRun) {
			sale := r.start(false, false, declined)
			sale.State = SaleDeclined
			r.status(sale, declined, "failed")
		}},
		{"3D open, then paid", func(r *contractRun) {
			sale := r.start(true, true, contractAnswer{"success": true, "status": "pending", "amount": contractAmount, "currency": "TRY"})
			r.stored(sale, "pending")
			sale.State = SaleOpen
			r.status(sale, contractAnswer{"success": false, "status": "pending", "amount": contractAmount, "currency": "TRY", "resultCode": "PROCESSING"}, "pending")
			sale.State = SalePaid
			r.returns(sale, true, paid)
			r.status(sale, paid, "successful")
		}},
		{"3D rejected", func(r *contractRun) {
			sale := r.start(true, true, contractAnswer{"success": true, "status": "pending", "amount": contractAmount, "currency": "TRY"})
			sale.State = SaleDeclined
			r.returns(sale, false, declined)
			r.status(sale, declined, "failed")
		}},
		{"refunded in parts", func(r *contractRun) {
			sale := r.start(false, true, paid)
			r.refund(&sale, 40.1, true)
			r.stored(sale, "successful")
			r.status(sale, contractAnswer{"success": true, "status": "successful", "amount": contractAmount, "currency": "TRY", "refundedAmount": 40.1}, "successful")
			r.refund(&sale, 60.4, true)
			r.stored(sale, "refunded")
			r.status(sale, contractAnswer{"success": false, "status": "refunded", "amount": contractAmount, "currency": "TRY", "refundedAmount": contractAmount}, "refunded")
		}},
		{"refund refused", func(r *contractRun) {
			sale := r.start(false, true, paid)
			r.refund(&sale, 40.1, false)
			r.status(sale, paid, "successful")
		}},
		{"cancelled twice", func(r *contractRun) {
			sale := r.start(false, true, paid)
			r.cancel(&sale, true, cancelled)
			r.stored(sale, "cancelled")
			r.status(sale, contractAnswer{"success": false, "status": "cancelled", "amount": contractAmount, "currency": "TRY"}, "cancelled")
			r.cancel(&sale, true, cancelled)
		}},
		{"cancel refused", func(r *contractRun) {
			sale := r.start(false, true, paid)
			r.cancel(&sale, false, refused)
			r.status(sale, paid, "successful")
		}},
		{"outcome unknown, then paid", func(r *contractRun) {
			r.bank.StartUnsure()
			sale := r.pay(false, unsure)
			r.stored(sale, "pending")
			r.status(sale, paid, "successful")
		}},
		{"inquiry refused", func(r *contractRun) {
			sale := r.start(false, true, paid)
			r.bank.RefuseInquiry()
			if resp, err := r.payments.GetPaymentStatus(r.ctx, contractEnv, r.name, provider.GetPaymentStatusRequest{PaymentID: sale.PaymentID}); err == nil {
				r.t.Errorf("a refused inquiry answered %+v, want an error", resp)
			}
			r.stored(sale, "successful")
			r.status(sale, paid, "successful")
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			r := *run
			r.t = t
			scenario.run(&r)
		})
	}
}

// start makes a payment of contractAmount and checks the answer.
func (r *contractRun) start(use3D, approved bool, want contractAnswer) Sale {
	r.t.Helper()
	r.bank.Start(use3D, approved)
	return r.pay(use3D, want)
}

// pay sends the payment to the bank as scripted and checks the answer.
func (r *contractRun) pay(use3D bool, want contractAnswer) Sale {
	r.t.Helper()
	request := PaymentRequest()
	request.ID = fmt.Sprintf("%s-%d", r.name, time.Now().UnixNano())
	request.Amount, request.InstallmentCount, request.Use3D = contractAmount, 1, use3D
	resp, err := r.payments.CreatePayment(r.ctx, contractEnv, r.name, request)
	if err != nil {
		r.t.Fatalf("start: %v", err)
	}
	r.check("start", resp, want)
	if resp.PaymentID == "" || (use3D && resp.HTML == "") {
		r.t.Fatalf("start answered no payment id or no 3D page: %+v", resp)
	}
	return Sale{PaymentID: resp.PaymentID, State: SalePaid, Amount: contractAmount, Page: resp.HTML}
}

// returns posts the payer's 3D form back and checks the answer.
func (r *contractRun) returns(sale Sale, approved bool, want contractAnswer) {
	r.t.Helper()
	r.bank.Record(sale)
	callback, form := r.bank.Return(sale, approved)
	state := callbackState.FindStringSubmatch(callback)
	if state == nil {
		r.t.Fatalf("no callback state in %q", callback)
	}
	resp, err := r.payments.Complete3DPayment(r.ctx, r.name, state[1], form)
	if err != nil {
		r.t.Fatalf("3D return: %v", err)
	}
	r.check("3D return", resp, want)
}

func (r *contractRun) status(sale Sale, want contractAnswer, stored string) {
	r.t.Helper()
	r.bank.Record(sale)
	resp, err := r.payments.GetPaymentStatus(r.ctx, contractEnv, r.name, provider.GetPaymentStatusRequest{PaymentID: sale.PaymentID})
	if err != nil {
		r.t.Fatalf("status: %v", err)
	}
	r.check("status", resp, want)
	r.stored(sale, stored)
}

func (r *contractRun) refund(sale *Sale, amount float64, approved bool) {
	r.t.Helper()
	r.bank.Record(*sale)
	r.bank.Operation(approved)
	resp, err := r.payments.RefundPayment(r.ctx, contractEnv, r.name, provider.RefundRequest{PaymentID: sale.PaymentID, RefundAmount: amount})
	if err != nil {
		r.t.Fatalf("refund: %v", err)
	}
	want := contractAnswer{"success": true, "status": "refunded", "refundAmount": amount}
	if approved {
		sale.Refunds = append(sale.Refunds, amount)
	} else {
		want = contractAnswer{"success": false, "status": "failed", "refundAmount": amount, "resultCode": "DECLINED"}
	}
	r.check("refund", resp, want)
}

func (r *contractRun) cancel(sale *Sale, approved bool, want contractAnswer) {
	r.t.Helper()
	r.bank.Record(*sale)
	r.bank.Operation(approved)
	resp, err := r.payments.CancelPayment(r.ctx, contractEnv, r.name, provider.CancelRequest{PaymentID: sale.PaymentID})
	if err != nil {
		r.t.Fatalf("cancel: %v", err)
	}
	if approved {
		sale.State = SaleCancelled
	}
	r.check("cancel", resp, want)
}

// check compares the contract keys of an answer as the consumer reads them; a missing key is a difference.
func (r *contractRun) check(step string, answer any, want contractAnswer) {
	r.t.Helper()
	encoded, err := json.Marshal(answer)
	if err != nil {
		r.t.Fatal(err)
	}
	var all map[string]any
	if err := json.Unmarshal(encoded, &all); err != nil {
		r.t.Fatal(err)
	}
	got := contractAnswer{}
	for _, key := range []string{"success", "status", "amount", "currency", "refundAmount", "refundedAmount", "resultCode"} {
		if v, ok := all[key]; ok {
			got[key] = v
		}
	}
	if !maps.Equal(got, want) {
		r.t.Errorf("%s answered %v, want %v (%s)", step, got, want, encoded)
	}
	if all["paymentId"] == nil || all["message"] == nil {
		r.t.Errorf("%s answered no paymentId or no message: %s", step, encoded)
	}
}

// stored checks the status of the payments row.
func (r *contractRun) stored(sale Sale, want string) {
	r.t.Helper()
	var got string
	if err := config.App().DB.QueryRow(`SELECT status FROM payments WHERE tenant_id = $1 AND provider_payment_id = $2`, r.tenant, sale.PaymentID).Scan(&got); err != nil || got != want {
		r.t.Errorf("payments row %q (%v), want %q", got, err, want)
	}
}

// newTenant creates a tenant and removes it with every row the scenarios write for it.
func newTenant(t *testing.T, table string) int {
	t.Helper()
	db := config.App().DB
	var id int
	if err := db.QueryRow(`INSERT INTO tenants (username, password) VALUES ($1, 'not-a-login') RETURNING id`,
		fmt.Sprintf("contract-%s-%d", table, time.Now().UnixNano())).Scan(&id); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		for _, name := range []string{"payment_operations", "payments", "callbacks", table} {
			if _, err := db.Exec(`DELETE FROM `+name+` WHERE tenant_id = $1`, id); err != nil {
				t.Errorf("clean %s: %v", name, err)
			}
		}
		if _, err := db.Exec(`DELETE FROM tenants WHERE id = $1`, id); err != nil {
			t.Errorf("delete tenant: %v", err)
		}
	})
	return id
}
