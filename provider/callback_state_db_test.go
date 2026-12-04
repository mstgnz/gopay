package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mstgnz/gopay/infra/config"
)

// insertTokenRow writes a callbacks row whose expires_at is now() plus expiresIn on the database
// clock (a negative interval makes it already expired) and returns it with the token its URL carries.
func insertTokenRow(t *testing.T, providerName, paymentID string, used bool, expiresIn string) (int64, string) {
	t.Helper()
	token, tokenHash, err := newCallbackToken()
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	err = config.App().DB.QueryRow(
		`INSERT INTO callbacks (tenant_id, provider, payment_id, state_data, expires_at, used, token_hash)
		 VALUES (1, $1, $2::text, jsonb_build_object('paymentId', $2::text), now() + $3::interval, $4, $5) RETURNING id`,
		providerName, paymentID, expiresIn, used, tokenHash,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert callbacks row: %v", err)
	}
	deleteCallbackRowOnCleanup(t, id)
	return id, token
}

// insertCallbackRow is insertTokenRow for a test that never presents the token.
func insertCallbackRow(t *testing.T, providerName, paymentID string, used bool, expiresIn string) int64 {
	t.Helper()
	id, _ := insertTokenRow(t, providerName, paymentID, used, expiresIn)
	return id
}

func deleteCallbackRowOnCleanup(t *testing.T, id int64) {
	t.Cleanup(func() {
		if _, err := config.App().DB.Exec(`DELETE FROM callbacks WHERE id = $1`, id); err != nil {
			t.Errorf("delete callbacks row %d: %v", id, err)
		}
	})
}

// callbackRowID finds the row a token was issued for.
func callbackRowID(t *testing.T, token string) int64 {
	t.Helper()
	var id int64
	if err := config.App().DB.QueryRow(`SELECT id FROM callbacks WHERE token_hash = $1`, callbackTokenHash(token)).Scan(&id); err != nil {
		t.Fatalf("callbacks row for token: %v", err)
	}
	return id
}

func storeTestCallbackState(t *testing.T, paymentID string) string {
	t.Helper()
	token, err := StoreCallbackState(context.Background(), CallbackState{
		TenantID: 1, Provider: "paycell", PaymentID: paymentID, Amount: 10, Environment: "sandbox",
	})
	if err != nil {
		t.Fatalf("StoreCallbackState: %v", err)
	}
	deleteCallbackRowOnCleanup(t, callbackRowID(t, token))
	return token
}

func TestStoreCallbackState_ExpiresOnDatabaseClock(t *testing.T) {
	requireTestDB(t)
	token := storeTestCallbackState(t, fmt.Sprintf("cbstore-%d", time.Now().UnixNano()))

	var seconds float64
	err := config.App().DB.QueryRow(
		`SELECT EXTRACT(EPOCH FROM expires_at - now())::float8 FROM callbacks WHERE id = $1`, callbackRowID(t, token),
	).Scan(&seconds)
	if err != nil {
		t.Fatalf("read expires_at: %v", err)
	}
	if ttl := CallbackStateTTL.Seconds(); seconds > ttl || seconds < ttl-5 {
		t.Errorf("expires in %.0fs, want about %.0fs", seconds, ttl)
	}
}

// The state in a callback URL is a random token; the row's numeric id must not open it, or recent
// ids could be walked to spend payers' 3D sessions and read their redirect pages.
func TestCallbackStateTokenCannotBeWalkedByID(t *testing.T) {
	requireTestDB(t)
	ctx := context.Background()
	token := storeTestCallbackState(t, fmt.Sprintf("cbtoken-%d", time.Now().UnixNano()))

	if !callbackTokenPattern.MatchString(token) {
		t.Fatalf("issued state %q is not a token", token)
	}
	id := callbackRowID(t, token)
	if _, err := RetrieveCallbackState(ctx, "paycell", strconv.FormatInt(id, 10)); !errors.Is(err, ErrInvalidCallbackState) {
		t.Fatalf("numeric id of a token row: err = %v, want invalid state", err)
	}
	var stored string
	if err := config.App().DB.QueryRow(`SELECT token_hash FROM callbacks WHERE id = $1`, id).Scan(&stored); err != nil ||
		stored == token || stored != callbackTokenHash(token) {
		t.Errorf("stored %q: want the token's hash, never the token (%v)", stored, err)
	}
	if _, err := RetrieveCallbackState(ctx, "paycell", token); err != nil {
		t.Fatalf("token after the id was refused: %v", err)
	}
}

// Nkolay writes its reference code into the state after storing it, addressing it by the URL's state.
func TestUpdateCallbackState_ByToken(t *testing.T) {
	requireTestDB(t)
	ctx := context.Background()
	token := storeTestCallbackState(t, fmt.Sprintf("cbupd-%d", time.Now().UnixNano()))
	id := callbackRowID(t, token)

	ref := fmt.Sprintf("REF-%d", id)
	if err := UpdateCallbackState(ctx, token, ref); err != nil {
		t.Fatalf("UpdateCallbackState: %v", err)
	}
	var paymentID, inState string
	if err := config.App().DB.QueryRow(`SELECT payment_id, state_data->>'paymentId' FROM callbacks WHERE id = $1`, id).
		Scan(&paymentID, &inState); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if paymentID != ref || inState != ref {
		t.Errorf("payment_id %q, state paymentId %q; want %q", paymentID, inState, ref)
	}
	for _, state := range []string{"12abc", strconv.FormatInt(id, 10)} {
		if err := UpdateCallbackState(ctx, state, "REF"); !errors.Is(err, ErrInvalidCallbackState) {
			t.Errorf("state %q: err = %v, want invalid state", state, err)
		}
	}
}

func TestRetrieveCallbackState_AcceptsOnce(t *testing.T) {
	requireTestDB(t)
	paymentID := fmt.Sprintf("cbonce-%d", time.Now().UnixNano())
	stateID := storeTestCallbackState(t, paymentID)
	ctx := context.Background()

	state, err := RetrieveCallbackState(ctx, "paycell", stateID)
	if err != nil {
		t.Fatalf("first RetrieveCallbackState: %v", err)
	}
	if state.PaymentID != paymentID {
		t.Errorf("paymentID = %q, want %q", state.PaymentID, paymentID)
	}

	if _, err := RetrieveCallbackState(ctx, "paycell", stateID); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Errorf("second RetrieveCallbackState: err = %v, want already used", err)
	}
}

// The expiry is the database's: before this check moved into SQL, lib/pq read the zoneless
// expires_at as UTC and a callback was accepted hours after it expired.
func TestRetrieveCallbackState_RefusesExpired(t *testing.T) {
	requireTestDB(t)
	id, token := insertTokenRow(t, "paycell", fmt.Sprintf("cbexpired-%d", time.Now().UnixNano()), false, "-1 second")
	ctx := context.Background()

	if _, err := RetrieveCallbackState(ctx, "paycell", token); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("err = %v, want expired", err)
	}
	var used bool
	if err := config.App().DB.QueryRow(`SELECT used IS TRUE FROM callbacks WHERE id = $1`, id).Scan(&used); err != nil {
		t.Fatalf("read used: %v", err)
	}
	if used {
		t.Error("a refused callback marked the state used")
	}

	unknown, _, err := newCallbackToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RetrieveCallbackState(ctx, "paycell", unknown); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("unknown token: err = %v, want not found", err)
	}
}

// A state completed through another provider's callback route must be refused without spending it,
// so the payer's real callback still completes it.
func TestRetrieveCallbackState_RefusesAnotherProvider(t *testing.T) {
	requireTestDB(t)
	stateID := storeTestCallbackState(t, fmt.Sprintf("cbprovider-%d", time.Now().UnixNano()))
	ctx := context.Background()

	if _, err := RetrieveCallbackState(ctx, "ziraat", stateID); err == nil || !strings.Contains(err.Error(), "another provider") {
		t.Fatalf("other provider: err = %v, want another provider", err)
	}
	if _, err := RetrieveCallbackState(ctx, "paycell", stateID); err != nil {
		t.Errorf("own provider after a refused attempt: %v", err)
	}

	// The provider check comes first, so a wrong route learns nothing about used or expired rows.
	_, spent := insertTokenRow(t, "paycell", fmt.Sprintf("cbprovider-spent-%d", time.Now().UnixNano()), true, "-1 minute")
	if _, err := RetrieveCallbackState(ctx, "ziraat", spent); err == nil || !strings.Contains(err.Error(), "another provider") {
		t.Errorf("spent row on another route: err = %v, want another provider", err)
	}
}

// The service passes the route's provider, not the state, as the provider: two adjacent string
// parameters that would still compile if swapped.
func TestComplete3DPayment_RefusesStateOfAnotherProvider(t *testing.T) {
	requireTestDB(t)
	stateID := storeTestCallbackState(t, fmt.Sprintf("cbservice-%d", time.Now().UnixNano()))

	_, err := NewPaymentService(nil, nil).Complete3DPayment(context.Background(), "ziraat", stateID, map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "another provider") {
		t.Errorf("err = %v, want the state refused as another provider's", err)
	}
}

func TestRetrieveCallbackState_ConcurrentCallbacksAcceptOne(t *testing.T) {
	requireTestDB(t)
	stateID := storeTestCallbackState(t, fmt.Sprintf("cbrace-%d", time.Now().UnixNano()))

	const callers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted := 0
	for range callers {
		wg.Go(func() {
			if _, err := RetrieveCallbackState(context.Background(), "paycell", stateID); err == nil {
				mu.Lock()
				accepted++
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if accepted != 1 {
		t.Errorf("%d of %d concurrent callbacks accepted, want 1", accepted, callers)
	}
}

func TestCleanupExpiredCallbackStates_KeepsRetention(t *testing.T) {
	requireTestDB(t)
	session := fmt.Sprintf("cbclean-%d", time.Now().UnixNano())
	beyond := fmt.Sprintf("-%d seconds", int(CallbackStateRetention.Seconds())+3600)

	kept := map[string]int64{
		"open":           insertCallbackRow(t, "paycell", session+"-open", false, "10 minutes"),
		"expired unused": insertCallbackRow(t, "paycell", session+"-unused", false, "-1 minute"),
		"expired used":   insertCallbackRow(t, "paycell", session+"-used", true, "-1 minute"),
	}
	gone := insertCallbackRow(t, "paycell", session+"-old", true, beyond)

	if err := CleanupExpiredCallbackStates(context.Background()); err != nil {
		t.Fatalf("CleanupExpiredCallbackStates: %v", err)
	}

	exists := func(id int64) bool {
		var ok bool
		if err := config.App().DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM callbacks WHERE id = $1)`, id).Scan(&ok); err != nil {
			t.Fatalf("read callbacks row %d: %v", id, err)
		}
		return ok
	}
	for name, id := range kept {
		if !exists(id) {
			t.Errorf("%s row deleted inside the retention window", name)
		}
	}
	if exists(gone) {
		t.Error("row past the retention window kept")
	}
}

func TestCallbackStateOf(t *testing.T) {
	requireTestDB(t)
	session := fmt.Sprintf("cbphase-%d", time.Now().UnixNano())

	insertCallbackRow(t, "paycell", session+"-open", false, "10 minutes")
	insertCallbackRow(t, "paycell", session+"-closed", false, "-1 minute")
	insertCallbackRow(t, "paycell", session+"-accepted", true, "-1 minute")
	// A retried start leaves a second row; one accepted row decides.
	insertCallbackRow(t, "paycell", session+"-accepted", false, "10 minutes")
	insertCallbackRow(t, "nkolay", session+"-other", true, "10 minutes")

	ctx := context.Background()
	for _, tt := range []struct {
		provider, paymentID string
		want                CallbackPhase
	}{
		{"paycell", session + "-open", CallbackOpen},
		{"paycell", session + "-closed", CallbackClosed},
		{"paycell", session + "-accepted", CallbackAccepted},
		{"paycell", session + "-none", CallbackClosed},
		{"paycell", session + "-other", CallbackClosed},
	} {
		got, err := CallbackStateOf(ctx, testTenant, tt.provider, tt.paymentID)
		if err != nil {
			t.Fatalf("CallbackStateOf(%s, %s): %v", tt.provider, tt.paymentID, err)
		}
		if got != tt.want {
			t.Errorf("CallbackStateOf(%s, %s) = %v, want %v", tt.provider, tt.paymentID, got, tt.want)
		}
	}

	// The rows belong to tenant 1: another tenant sees none of them, and no tenant is refused.
	for _, id := range []string{session + "-open", session + "-accepted"} {
		if got, err := CallbackStateOf(ctx, 2, "paycell", id); err != nil || got != CallbackClosed {
			t.Errorf("CallbackStateOf(tenant 2, %s) = %v, %v; want closed, as for a payment it does not have", id, got, err)
		}
	}
	if _, err := CallbackStateOf(ctx, 0, "paycell", session+"-open"); !errors.Is(err, ErrNoTenant) {
		t.Errorf("CallbackStateOf without a tenant: err = %v, want ErrNoTenant", err)
	}
}

// formLogger keeps the request logged for the 3D callback row.
type formLogger struct {
	recLogger
	callback any
}

func (l *formLogger) LogRequest(ctx context.Context, tenantID int, providerName, method, endpoint string, request any, userAgent, clientIP string) (int64, error) {
	if endpoint == Complete3DEndpoint {
		l.callback = request
	}
	return l.recLogger.LogRequest(ctx, tenantID, providerName, method, endpoint, request, userAgent, clientIP)
}

// formProvider keeps the data Complete3DPayment hands to the provider.
type formProvider struct {
	scriptedProvider
	data map[string]string
}

func (p *formProvider) Clone() PaymentProvider { return p }
func (p *formProvider) Complete3DPayment(_ context.Context, _ *CallbackState, data map[string]string) (*PaymentResponse, error) {
	p.data = maps.Clone(data)
	return p.resp, nil
}

// The callback row logs GoPay's values from the stored state and the payer's form apart, while the
// provider still gets the payer's fields with GoPay's values on top.
func TestComplete3DPaymentLogsThePayerFormApart(t *testing.T) {
	requireTestDB(t)
	stateID, err := StoreCallbackState(context.Background(), CallbackState{
		TenantID: 1, Provider: "paycell", PaymentID: "X2", Amount: 10, Currency: "TRY", ClientIP: "1.2.3.4", Environment: "sandbox",
	})
	if err != nil {
		t.Fatalf("StoreCallbackState: %v", err)
	}
	deleteCallbackRowOnCleanup(t, callbackRowID(t, stateID))

	p := &formProvider{scriptedProvider: scriptedProvider{resp: &PaymentResponse{Success: true, Status: StatusSuccessful, PaymentID: "X2"}}}
	GetProviderCache().Set(1, "paycell", "sandbox", p)
	t.Cleanup(func() { GetProviderCache().Delete(1, "paycell", "sandbox") })
	log := &formLogger{}

	posted := map[string]string{"state": stateID, "paymentId": "forged", "providerProvisionRequest": "forged", "mdStatus": "1"}
	if _, err := NewPaymentService(log, newFakeStore()).Complete3DPayment(context.Background(), "paycell", stateID, maps.Clone(posted)); err != nil {
		t.Fatalf("Complete3DPayment: %v", err)
	}

	gopay := map[string]string{"paymentId": "X2", "amount": "10.00", "currency": "TRY", "clientIp": "1.2.3.4"}
	logged, ok := log.callback.(map[string]any)
	if !ok || len(logged) != len(gopay)+1 {
		t.Fatalf("logged callback request %v; want GoPay's %d values and %s", log.callback, len(gopay), CallbackFormKey)
	}
	for k, v := range gopay {
		if logged[k] != v {
			t.Errorf("logged %s = %v, want %q from the state", k, logged[k], v)
		}
	}
	if form, ok := logged[CallbackFormKey].(map[string]string); !ok || !maps.Equal(form, posted) {
		t.Errorf("logged %s = %v, want the payer's fields %v", CallbackFormKey, logged[CallbackFormKey], posted)
	}

	want := maps.Clone(posted)
	maps.Copy(want, gopay)
	if !maps.Equal(p.data, want) {
		t.Errorf("provider data %v, want %v", p.data, want)
	}
}
