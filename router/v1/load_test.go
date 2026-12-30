package v1

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/provider"
)

// hit is one answered request of a load run.
type hit struct {
	answer
	took time.Duration
}

// burst sends n requests over real connections, at most width at a time, and returns every answer.
func burst(t *testing.T, server *httptest.Server, token string, n, width int, request func(i int) (method, path, body string)) []hit {
	t.Helper()
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: width}}
	defer client.CloseIdleConnections()
	hits := make([]hit, n)
	next := make(chan int)
	var wg sync.WaitGroup
	for range width {
		wg.Go(func() {
			for i := range next {
				method, path, body := request(i)
				req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
				if err != nil {
					t.Error(err)
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+token)
				began := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					t.Errorf("request %d: %v", i, err)
					continue
				}
				a, err := decodeAnswer(resp)
				if err != nil {
					t.Errorf("request %d: %v", i, err)
				}
				hits[i] = hit{answer: a, took: time.Since(began)}
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
	return hits
}

func byStatus(hits []hit) map[int]int {
	m := map[int]int{}
	for _, h := range hits {
		m[h.Status]++
	}
	return m
}

func report(t *testing.T, name string, hits []hit, total time.Duration) {
	t.Helper()
	took := make([]time.Duration, len(hits))
	for i, h := range hits {
		took[i] = h.took
	}
	slices.Sort(took)
	at := func(p int) time.Duration { return took[(len(took)-1)*p/100].Round(time.Millisecond) }
	t.Logf("%s: %d requests in %v, %.0f/s, p50 %v, p95 %v, max %v, statuses %v", name, len(hits),
		total.Round(time.Millisecond), float64(len(hits))/total.Seconds(), at(50), at(95), at(100), byStatus(hits))
}

// Load numbers are logged, not asserted: they depend on the machine. What is asserted holds under any
// load: every order is charged once, every refund is paid once, and nothing answers 5xx.
func TestLoadDistinctPaymentsAllSucceedOnce(t *testing.T) {
	api := newFlow(t)
	shop := api.newTenant()
	bank := shop.useFakeBank()
	bank.set(func(b *bankLedger) { b.delay = 5 * time.Millisecond })
	server := httptest.NewServer(api.router)
	defer server.Close()

	n := 1000
	if testing.Short() {
		n = 100
	}
	began := time.Now()
	starts := burst(t, server, shop.token, n, 50, func(int) (string, string, string) {
		return http.MethodPost, paymentsPath(""), encode(t, startBody(unique("load"), 10, false))
	})
	report(t, "starts", starts, time.Since(began))
	ids := map[string]bool{}
	for _, h := range starts {
		if h.Status != http.StatusOK {
			t.Fatalf("status %d: %s", h.Status, h.Body)
		}
		ids[h.data(t)["paymentId"].(string)] = true
	}
	if len(ids) != n || bank.called("payment") != n {
		t.Errorf("%d ids and %d charges for %d orders", len(ids), bank.called("payment"), n)
	}
	if rows := count(t, `SELECT count(*) FROM payments WHERE tenant_id = $1 AND status = 'successful'`, shop.id); rows != n {
		t.Errorf("%d successful payments stored, want %d", rows, n)
	}

	began = time.Now()
	paid := make([]string, 0, n)
	for id := range ids {
		paid = append(paid, id)
	}
	statuses := burst(t, server, shop.token, n, 50, func(i int) (string, string, string) {
		return http.MethodGet, paymentsPath("/" + paid[i]), ""
	})
	report(t, "status queries", statuses, time.Since(began))
	if got := byStatus(statuses); got[http.StatusOK] != n {
		t.Errorf("status queries answered %v", got)
	}

	// Half of them give a part back: each status must report its own refund and nobody else's.
	began = time.Now()
	refunds := burst(t, server, shop.token, n/2, 50, func(i int) (string, string, string) {
		return http.MethodPost, paymentsPath("/refund"), encode(t, map[string]any{"paymentId": paid[i], "refundAmount": 4})
	})
	report(t, "partial refunds", refunds, time.Since(began))
	if got := byStatus(refunds); got[http.StatusOK] != n/2 || bank.called("refund") != n/2 {
		t.Errorf("refunds answered %v, the bank saw %d", got, bank.called("refund"))
	}
	statuses = burst(t, server, shop.token, n, 50, func(i int) (string, string, string) {
		return http.MethodGet, paymentsPath("/" + paid[i]), ""
	})
	for i, h := range statuses {
		var want any
		if i < n/2 {
			want = 4.0
		}
		if data := h.data(t); data["status"] != "successful" || data["refundedAmount"] != want {
			t.Fatalf("payment %d of %d answered %s", i, n, h.Body)
		}
	}
}

// A second refund of the rest while the first still runs must wait, and the payment turns to refunded
// only when all of it is back.
func TestLoadSimultaneousPartialRefundsNeverExceedOne(t *testing.T) {
	api := newFlow(t)
	shop := api.newTenant()
	bank := shop.useFakeBank()
	id := shop.start(100)
	bank.set(func(b *bankLedger) { b.delay = time.Second })
	server := httptest.NewServer(api.router)
	defer server.Close()

	refund := encode(t, map[string]any{"paymentId": id, "refundAmount": 50})
	stored := func() string {
		var status string
		if err := config.App().DB.QueryRow(`SELECT status FROM payments WHERE tenant_id = $1 AND provider_payment_id = $2`, shop.id, id).Scan(&status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	for round, want := range []string{"successful", "refunded"} {
		hits := burst(t, server, shop.token, 10, 10, func(int) (string, string, string) { return http.MethodPost, paymentsPath("/refund"), refund })
		if got := byStatus(hits); got[http.StatusOK] != 1 || got[http.StatusConflict] != 9 {
			t.Errorf("round %d answers %v, want one 200 and 9 times 409", round, got)
		}
		if got := stored(); got != want {
			t.Errorf("after round %d the payment is stored as %s, want %s", round, got, want)
		}
	}
	if p := bank.payment(id); p.refunded != 100 || p.refunds != 2 {
		t.Errorf("the bank returned %v in %d refunds", p.refunded, p.refunds)
	}
}

func TestLoadSimultaneousStartsOfOneOrderChargeOnce(t *testing.T) {
	api := newFlow(t)
	shop := api.newTenant()
	bank := shop.useFakeBank()
	bank.set(func(b *bankLedger) { b.delay = time.Second }) // longer than the burst takes to arrive
	server := httptest.NewServer(api.router)
	defer server.Close()

	body := encode(t, startBody(unique("same-order"), 10, false))
	hits := burst(t, server, shop.token, 20, 20, func(int) (string, string, string) { return http.MethodPost, paymentsPath(""), body })
	if got := byStatus(hits); got[http.StatusOK] != 1 || got[http.StatusConflict] != 19 {
		t.Errorf("answers %v, want one 200 and 19 times 409", got)
	}
	for _, h := range hits {
		if h.Status == http.StatusConflict && h.ErrorCode != provider.CodePaymentInProgress {
			t.Errorf("409 carries errorCode %q", h.ErrorCode)
		}
	}
	if n := bank.called("payment"); n != 1 {
		t.Errorf("the card was charged %d times", n)
	}
}

func TestLoadSimultaneousRefundsAndCancelsMoveMoneyOnce(t *testing.T) {
	api := newFlow(t)
	shop := api.newTenant()
	bank := shop.useFakeBank()
	id := shop.start(100)
	bank.set(func(b *bankLedger) { b.delay = time.Second })
	server := httptest.NewServer(api.router)
	defer server.Close()

	refund := encode(t, map[string]any{"paymentId": id, "refundAmount": 100})
	hits := burst(t, server, shop.token, 20, 20, func(i int) (string, string, string) {
		if i%2 == 0 {
			return http.MethodDelete, paymentsPath("/" + id), "{}"
		}
		return http.MethodPost, paymentsPath("/refund"), refund
	})
	if got := byStatus(hits); got[http.StatusOK] != 1 || got[http.StatusConflict] != 19 {
		t.Errorf("answers %v, want one 200 and 19 times 409", got)
	}
	if p := bank.payment(id); bank.called("refund")+bank.called("cancel") != 1 || p.refunded > 100 {
		t.Errorf("the bank saw %d refunds and %d cancels", bank.called("refund"), bank.called("cancel"))
	}
}

// A saved card starts through its own service, so its lock needs its own proof.
func TestLoadSimultaneousSavedCardStartsChargeOnce(t *testing.T) {
	api := newFlow(t)
	shop := api.newTenant()
	bank := shop.useFakeBank()
	card := map[string]any{"msisdn": "5001112233", "card": startBody("x", 1, false)["cardInfo"]}
	shop.pay(http.MethodPost, "/cards/register", card).want(t, http.StatusOK)
	var list []provider.SavedCard
	shop.pay(http.MethodGet, "/cards?msisdn=5001112233", nil).want(t, http.StatusOK).into(t, &list)
	bank.set(func(b *bankLedger) { b.delay = time.Second })
	server := httptest.NewServer(api.router)
	defer server.Close()

	body := encode(t, map[string]any{"amount": 10, "currency": "TRY", "conversationId": unique("same-order")})
	path := paymentsPath("/cards/" + strconv.Itoa(list[0].ID) + "/pay")
	hits := burst(t, server, shop.token, 10, 10, func(int) (string, string, string) { return http.MethodPost, path, body })
	if got := byStatus(hits); got[http.StatusOK] != 1 || got[http.StatusConflict] != 9 {
		t.Errorf("answers %v, want one 200 and 9 times 409", got)
	}
	if n := bank.called("savedcard"); n != 1 {
		t.Errorf("the card was charged %d times", n)
	}
}

func TestRateLimitAnswers429(t *testing.T) {
	requireTestDB(t)
	t.Setenv("TENANT_STATUS_RATE_LIMIT", "1") // plus the limiter's burst allowance of 10
	api := newFlowWithLimits(t)
	shop, other := api.newTenant(), api.newTenant()
	shop.useFakeBank()
	other.useFakeBank()
	limited := 0
	for range 15 {
		if a := shop.pay(http.MethodGet, "/none", nil); a.Status == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited != 4 {
		t.Errorf("%d of 15 limited, want 4", limited)
	}
	if a := other.pay(http.MethodGet, "/none", nil); a.Status == http.StatusTooManyRequests {
		t.Error("one tenant spent another's limit")
	}
}
