package v1

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mstgnz/gopay/infra/auth"
	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/infra/logger"
	"github.com/mstgnz/gopay/infra/postgres"
	"github.com/mstgnz/gopay/provider"
)

func TestAuthFlow(t *testing.T) {
	api := newFlow(t)
	shop := api.newTenant()
	login := func(password string) answer {
		return api.send("", http.MethodPost, "/v1/auth/login", map[string]any{"username": shop.username, "password": password})
	}

	login("not-the-password").want(t, http.StatusUnauthorized)
	api.send("", http.MethodPost, "/v1/auth/login", map[string]any{"username": unique("nobody"), "password": "whatever"}).want(t, http.StatusUnauthorized)
	api.send("", http.MethodPost, "/v1/auth/login", map[string]any{"username": "x"}).want(t, http.StatusBadRequest)
	issued := login(shop.password).want(t, http.StatusOK).data(t)
	token, _ := issued["token"].(string)

	if p := api.send(token, http.MethodGet, "/v1/auth/profile", nil).want(t, http.StatusOK).data(t); p["username"] != shop.username || p["tenant_id"] != strconv.Itoa(shop.id) {
		t.Errorf("profile %v", p)
	}
	if v := api.send(token, http.MethodGet, "/v1/auth/validate", nil).want(t, http.StatusOK).data(t); v["valid"] != true {
		t.Errorf("validate %v", v)
	}
	api.send("not.a.token", http.MethodGet, "/v1/auth/validate", nil).want(t, http.StatusUnauthorized)
	basic := httptest.NewRequest(http.MethodGet, "/v1/auth/validate", nil)
	basic.Header.Set("Authorization", "Basic abc")
	api.serve(basic).want(t, http.StatusBadRequest)
	api.send(token, http.MethodPost, "/v1/auth/logout", map[string]any{}).want(t, http.StatusOK)

	refresh := func(token string) answer {
		return api.send("", http.MethodPost, "/v1/auth/refresh", map[string]any{"token": token})
	}
	if r := refresh(token).want(t, http.StatusOK).data(t); r["token"] == "" {
		t.Error("refresh gave no token")
	}
	refresh("not.a.token").want(t, http.StatusUnauthorized)
	refresh("").want(t, http.StatusBadRequest)

	// Registration is open only for the first tenant of an empty installation.
	if a := api.send("", http.MethodPost, "/v1/auth/register", map[string]any{"username": unique("late"), "password": "longenough"}); a.Status < 400 {
		t.Errorf("registration is open: %s", a.Body)
	}
	api.send("", http.MethodPost, "/v1/auth/register", map[string]any{"username": "x"}).want(t, http.StatusBadRequest)

	change := func(token string, body any) answer {
		return api.send(token, http.MethodPost, "/v1/auth/change-password", body)
	}
	change(token, "{").want(t, http.StatusBadRequest)
	change(token, map[string]any{"new_password": "x"}).want(t, http.StatusBadRequest)
	change(token, map[string]any{"new_password": "longenough"}).want(t, http.StatusBadRequest)
	change(token, map[string]any{"new_password": "longenough", "current_password": "not-the-password"}).want(t, http.StatusUnauthorized)
	change(token, map[string]any{"new_password": "longenough", "target_tenant_id": adminTenant}).want(t, http.StatusForbidden)
	change(token, map[string]any{"new_password": "longenough", "current_password": shop.password}).want(t, http.StatusOK)

	// The password change revokes every token issued before it, on every route that takes one.
	api.send(token, http.MethodGet, "/v1/auth/profile", nil).want(t, http.StatusUnauthorized)
	api.send(token, http.MethodGet, "/v1/auth/validate", nil).want(t, http.StatusUnauthorized)
	refresh(token).want(t, http.StatusUnauthorized)
	login("longenough").want(t, http.StatusOK)
}

func TestAdminManagesTenants(t *testing.T) {
	api := newFlow(t)
	admin, shop := api.admin(), api.newTenant()

	name := unique("made")
	create := map[string]any{"username": name, "password": "longenough"}
	shop.do(http.MethodPost, "/v1/auth/create-tenant", create).want(t, http.StatusForbidden)
	made := admin.do(http.MethodPost, "/v1/auth/create-tenant", create).want(t, http.StatusCreated)
	id := int(made.data(t)["tenant_id"].(float64))
	t.Cleanup(func() { deleteTenant(t, id) })
	if strings.Contains(made.Body, "longenough") || strings.Contains(made.Body, "$2a$") {
		t.Error("the answer carries the password or its hash")
	}
	admin.do(http.MethodPost, "/v1/auth/create-tenant", create).want(t, http.StatusConflict)
	admin.do(http.MethodPost, "/v1/auth/create-tenant", "{").want(t, http.StatusBadRequest)
	admin.do(http.MethodPost, "/v1/auth/create-tenant", map[string]any{"username": "x"}).want(t, http.StatusBadRequest)

	admin.do(http.MethodPost, "/v1/auth/change-password", map[string]any{"new_password": "even-longer", "target_tenant_id": id}).want(t, http.StatusOK)
	admin.do(http.MethodPost, "/v1/auth/change-password", map[string]any{"new_password": "even-longer", "target_tenant_id": 2000000000}).want(t, http.StatusNotFound)
	api.send("", http.MethodPost, "/v1/auth/login", map[string]any{"username": name, "password": "even-longer"}).want(t, http.StatusOK)

	if err := api.tenants.SetVerificationCode(id, "123456"); err != nil {
		t.Fatal(err)
	}
	if row, err := api.tenants.GetTenantByID(id); err != nil || row.Code == nil || *row.Code != "123456" {
		t.Errorf("code not stored: %+v, %v", row, err)
	}
	if err := api.tenants.ClearVerificationCode(id); err != nil {
		t.Fatal(err)
	}
	if row, err := api.tenants.GetTenantByID(id); err != nil || row.Code != nil {
		t.Errorf("code not cleared: %+v, %v", row, err)
	}
	if _, err := api.tenants.IssueToken(&auth.Tenant{ID: id}); err == nil {
		t.Error("a token was issued without the password hash that revokes it")
	}
}

func TestConfigFlow(t *testing.T) {
	api := newFlow(t)
	admin, shop := api.admin(), api.newTenant()
	const secret = "a-secret-terminal-password"
	var configs []map[string]string
	factory, err := provider.Get("payu")
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range factory().GetRequiredConfig(flowEnv) {
		value := field.Example
		if field.Key == "secretKey" {
			value = secret
		}
		configs = append(configs, map[string]string{"key": field.Key, "value": value})
	}
	body := func(change map[string]any) map[string]any {
		m := map[string]any{"tenantId": shop.id, "provider": "payu", "environment": flowEnv, "configs": configs}
		for k, v := range change {
			m[k] = v
		}
		return m
	}

	shop.do(http.MethodPost, "/v1/config/tenant", body(nil)).want(t, http.StatusForbidden)
	for name, change := range map[string]map[string]any{
		"bad tenant":       {"tenantId": -1},
		"no provider":      {"provider": ""},
		"bad environment":  {"environment": "test"},
		"unknown provider": {"provider": "nobank"},
		"no values":        {"configs": []map[string]string{{"key": "", "value": "x"}}},
		"missing keys":     {"configs": []map[string]string{{"key": "other", "value": "x"}}},
	} {
		if a := admin.do(http.MethodPost, "/v1/config/tenant", body(change)); a.Status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: %s", name, a.Status, a.Body)
		}
	}
	admin.do(http.MethodPost, "/v1/config/tenant", "{").want(t, http.StatusBadRequest)

	shop.do(http.MethodGet, "/v1/config/tenant?provider=payu", nil).want(t, http.StatusNotFound)
	shop.do(http.MethodGet, "/v1/config/tenant", nil).want(t, http.StatusBadRequest)
	admin.do(http.MethodPost, "/v1/config/tenant", body(nil)).want(t, http.StatusOK)
	if a := shop.do(http.MethodGet, "/v1/config/tenant?provider=payu", nil).want(t, http.StatusOK); strings.Contains(a.Body, secret) || !strings.Contains(a.Body, "secretKey") {
		t.Errorf("the config answer must name the key and hide its value: %s", a.Body)
	}
	if _, err := provider.GetProvider(shop.id, "payu", flowEnv); err != nil {
		t.Errorf("the stored config does not load: %v", err)
	}

	shop.do(http.MethodDelete, "/v1/config/tenant?provider=payu", nil).want(t, http.StatusForbidden)
	target := fmt.Sprintf("tenant_id=%d", shop.id)
	for _, query := range []string{"tenant_id=abc&provider=payu", "tenant_id=-4&provider=payu", target} {
		admin.do(http.MethodDelete, "/v1/config/tenant?"+query, nil).want(t, http.StatusBadRequest)
	}
	admin.do(http.MethodDelete, "/v1/config/tenant?provider=payu&"+target, nil).want(t, http.StatusOK)
	admin.do(http.MethodDelete, "/v1/config/tenant?provider=payu&"+target, nil).want(t, http.StatusNotFound)
	if _, err := provider.GetProvider(shop.id, "payu", flowEnv); err == nil {
		t.Error("a deleted config still serves payments")
	}
}

func TestLogFlow(t *testing.T) {
	api := newFlow(t)
	shop, other := api.newTenant(), api.newTenant()
	bank := shop.useFakeBank()
	id := shop.start(60)
	bank.set(func(b *bankLedger) { b.startErr = errors.New("bank said no") })
	shop.pay(http.MethodPost, "", startBody(unique("order"), 9, false)).want(t, http.StatusInternalServerError)

	logged := func(c *tenant, path string) float64 {
		t.Helper()
		n, _ := c.do(http.MethodGet, "/v1/logs/"+path, nil).want(t, http.StatusOK).data(t)["count"].(float64)
		return n
	}
	for path, want := range map[string]float64{
		"paycell":                     2,
		"Paycell?hours=48":            2, // the table name is matched without case
		"paycell/payment/" + id:       1,
		"paycell/payment/not-a-real1": 0,
		// Filters narrow alone and together.
		"paycell?paymentId=" + id:                                    1,
		"paycell?paymentId=not-a-real1":                              0,
		"paycell?status=successful":                                  1,
		"paycell?errorsOnly=true":                                    1,
		"paycell?status=successful&errorsOnly=true":                  0,
		"paycell?paymentId=" + id + "&status=failed":                 0,
		"paycell?paymentId=" + id + "&status=successful&hours=3":     1,
		"paycell?paymentId=" + id + "&errorsOnly=true":               0,
		"paycell?paymentId=not-a-real1&status=successful&hours=nope": 0,
	} {
		if got := logged(shop, path); got != want {
			t.Errorf("%s: %v rows, want %v", path, got, want)
		}
		if got := logged(other, path); got != 0 {
			t.Errorf("%s: another tenant reads %v rows", path, got)
		}
	}
	if a := shop.do(http.MethodGet, "/v1/logs/paycell/errors?hours=2", nil).want(t, http.StatusOK); !strings.Contains(a.Body, "PROVIDER_ERROR") {
		t.Errorf("the failed start is not among the errors: %s", a.Body)
	}
	stats, _ := shop.do(http.MethodGet, "/v1/logs/paycell/stats?hours=2", nil).want(t, http.StatusOK).data(t)["stats"].(map[string]any)
	if stats["total_requests"] != 2.0 || stats["total_amount"] != 69.0 || stats["success_count"] != 1.0 || stats["error_count"] != 1.0 || stats["success_rate"] != 50.0 {
		t.Errorf("stats %v", stats)
	}
	// The name reaches SQL as a table name, so only registered providers may pass.
	for _, path := range []string{"tenants", "tenants/errors", "tenants/stats", "tenants/payment/1"} {
		shop.do(http.MethodGet, "/v1/logs/"+path, nil).want(t, http.StatusBadRequest)
	}
}

func TestAnalyticsFlow(t *testing.T) {
	api := newFlow(t)
	shop, other, admin := api.newTenant(), api.newTenant(), api.admin()
	shop.useFakeBank()
	id := shop.start(80)
	// Configured providers are the ones the dashboard counts.
	if _, err := config.App().DB.Exec(`INSERT INTO tenant_configs (tenant_id, provider_id, environment, key, value)
		SELECT $1, id, 'sandbox', 'k', 'v' FROM providers WHERE name = 'paycell'`, shop.id); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		// The previous period: one payment of 40, a day and a half ago, answered slowly.
		`INSERT INTO payments (tenant_id, provider_id, environment, channel, consumer_reference, provider_payment_id, amount, currency, installment, status, created_at)
			SELECT tenant_id, provider_id, environment, channel, consumer_reference, 'previous', 40, currency, installment, 'successful', now() - interval '36 hours'
			FROM payments WHERE tenant_id = $1`,
		`INSERT INTO paycell (tenant_id, request_at, payment_id, amount, status, processing_ms, endpoint)
			VALUES ($1, now() - interval '36 hours', 'previous', 40, 'successful', 900000, '/payment/3d')`,
		// Status polls repeat the amount in the log; they are requests, not payments.
		`INSERT INTO paycell (tenant_id, request, payment_id, amount, status, endpoint)
			SELECT tenant_id, '{}', provider_payment_id, amount, 'successful', '/payment/status'
			FROM payments CROSS JOIN generate_series(1, 3) WHERE tenant_id = $1 AND amount = 80`,
	} {
		if _, err := config.App().DB.Exec(statement, shop.id); err != nil {
			t.Fatal(err)
		}
	}

	read := func(c *tenant, path string) map[string]any {
		t.Helper()
		return c.do(http.MethodGet, "/v1/analytics/"+path, nil).want(t, http.StatusOK).data(t)
	}
	own := fmt.Sprintf("tenant_id=%d", shop.id)

	for who, dash := range map[string]map[string]any{
		"own":              read(shop, "dashboard"),
		"admin for tenant": read(admin, "dashboard?provider_id=paycell&"+own),
	} {
		if dash["totalPayments"] != 1.0 || dash["totalVolume"] != 80.0 || dash["activeProviders"] != 1.0 || dash["successRate"] != 100.0 || dash["activeTenants"] != 1.0 {
			t.Errorf("%s dashboard %v", who, dash)
		}
		if dash["totalPaymentsChange"] != "No change from previous 24h" || dash["totalVolumeChange"] != "+100.0% from previous 24h" {
			t.Errorf("%s changes %v, %v", who, dash["totalPaymentsChange"], dash["totalVolumeChange"])
		}
	}
	// A tenant cannot widen its scope with tenant_id.
	if dash := read(other, "dashboard?"+own); dash["totalPayments"] != 0.0 || dash["totalPaymentsChange"] != "No previous data" {
		t.Errorf("another tenant's dashboard %v", dash)
	}
	if dash := read(admin, "dashboard?environment=production&"+own); dash["environment"] != "production" || dash["totalPayments"] != 0.0 {
		t.Errorf("filtered dashboard %v", dash)
	}
	read(admin, "dashboard") // every tenant

	list := func(c *tenant, path string) []map[string]any {
		t.Helper()
		var rows []map[string]any
		c.do(http.MethodGet, "/v1/analytics/"+path, nil).want(t, http.StatusOK).into(t, &rows)
		return rows
	}
	for who, rows := range map[string][]map[string]any{
		"own":              list(shop, "providers?provider_id=paycell"),
		"admin for tenant": list(admin, "providers?provider_id=paycell&environment=sandbox&"+own),
	} {
		if len(rows) != 1 || rows[0]["transactions"] != 1.0 || rows[0]["successRate"] != 100.0 || rows[0]["status"] != "online" {
			t.Errorf("%s provider statistics %v", who, rows)
		}
	}
	rows := list(shop, "activity?limit=5&provider_id=paycell&environment=sandbox")
	if len(rows) != 4 {
		t.Errorf("%d activities, want the start and three polls", len(rows))
	}
	for _, row := range rows {
		// The polls do not name the environment; it comes from their payment.
		if row["id"] != id || row["amount"] != "₺80.00" || row["status"] != "success" || row["environment"] != "sandbox" {
			t.Errorf("activity %v", row)
		}
	}
	if rows := list(shop, "activity?environment=production"); len(rows) != 0 {
		t.Errorf("sandbox requests listed as production: %v", rows)
	}
	if rows := list(other, "activity"); len(rows) != 0 {
		t.Errorf("another tenant reads %d activities", len(rows))
	}
	if rows := list(shop, "tenants"); len(rows) != 1 || rows[0]["name"] != shop.username {
		t.Errorf("a tenant sees tenants %v", rows)
	}
	if rows := list(admin, "tenants"); len(rows) < 3 {
		t.Errorf("the admin sees %d tenants", len(rows))
	}
	if rows := list(shop, "providers/list"); len(rows) == 0 {
		t.Error("no active provider")
	}

	now := time.Now()
	trends := read(admin, fmt.Sprintf("trends?provider_id=paycell&month=%d&year=%d&%s", now.Month(), now.Year(), own))
	volume, sum := trends["volume"].([]any), 0.0
	for _, v := range volume {
		sum += v.(float64)
	}
	// The payment of 40 counts only when a day and a half ago was still this month.
	if days := time.Date(now.Year(), now.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day(); len(volume) != days || (sum != 80 && sum != 120) {
		t.Errorf("trends: %d days with volume %v", len(volume), sum)
	}
	read(shop, "trends?month=2&year=2024")

	search := func(c *tenant, query string) answer {
		return c.do(http.MethodGet, "/v1/analytics/search?"+query, nil)
	}
	if a := search(shop, own+"&provider_id=paycell&payment_id="+id).want(t, http.StatusOK); !strings.Contains(a.Body, id) {
		t.Errorf("search: %s", a.Body)
	}
	search(admin, own+"&provider_id=paycell&payment_id="+id).want(t, http.StatusOK)
	search(other, own+"&provider_id=paycell&payment_id="+id).want(t, http.StatusForbidden)
	search(shop, own+"&provider_id=paycell&payment_id=none").want(t, http.StatusNotFound)
	for _, query := range []string{"", own, own + "&provider_id=paycell", "tenant_id=abc&provider_id=paycell&payment_id=x"} {
		search(shop, query).want(t, http.StatusBadRequest)
	}
}

func TestHealthFlow(t *testing.T) {
	api := newFlow(t)
	shop, admin := api.newTenant(), api.admin()
	api.send("", http.MethodGet, "/health", nil).want(t, http.StatusOK)
	shop.do(http.MethodGet, "/v1/health/details", nil).want(t, http.StatusForbidden)
	report := admin.do(http.MethodGet, "/v1/health/details", nil).want(t, http.StatusOK).data(t)
	if db := report["database"].(map[string]any); db["connected"] != true || db["version"] == "" {
		t.Errorf("database %v", db)
	}
	// Every registered provider is in the report; one missing would be a blind spot.
	providers := report["providers"].(map[string]any)
	for _, name := range provider.GetAvailableProviders() {
		if providers[name] == nil {
			t.Errorf("no health for %s", name)
		}
	}
	shop.do(http.MethodGet, "/v1/rate-limit/stats", nil).want(t, http.StatusOK)
}

func TestSystemEventsAreStoredAndSearched(t *testing.T) {
	api := newFlow(t)
	ctx, component := context.Background(), unique("component")
	t.Cleanup(func() {
		if _, err := config.App().DB.Exec(`DELETE FROM system_logs WHERE log->>'component' = $1`, component); err != nil {
			t.Error(err)
		}
	})
	tenantID := 7
	if err := api.pg.LogSystemEvent(ctx, postgres.SystemLog{Level: "warn", Message: "low", Component: component, TenantID: &tenantID, Data: map[string]any{"k": "v"}}); err != nil {
		t.Fatal(err)
	}
	filters := map[string]any{"level": "warn", "component": component, "start_date": time.Now().Add(-48 * time.Hour), "end_date": time.Now().Add(48 * time.Hour)}
	rows, err := api.pg.SearchSystemLogs(ctx, filters)
	if err != nil || len(rows) != 1 || rows[0].Message != "low" || rows[0].Data["k"] != "v" || *rows[0].TenantID != 7 {
		t.Fatalf("rows %+v, %v", rows, err)
	}
	filters["level"] = "error"
	if rows, err := api.pg.SearchSystemLogs(ctx, filters); err != nil || len(rows) != 0 {
		t.Errorf("level filter: %+v, %v", rows, err)
	}
	logger.Info("flow test") // the console logger must not need the database
}

func TestPaymentTotalsCountPaymentsByOutcome(t *testing.T) {
	api := newFlow(t)
	shop, ctx := api.newTenant(), context.Background()
	if _, err := config.App().DB.Exec(`INSERT INTO payments (tenant_id, provider_id, environment, channel, consumer_reference, provider_payment_id, amount, currency, installment, status)
		SELECT $1, p.id, 'sandbox', 'card_3d', v.status, v.status, v.amount, 'TRY', 1, v.status
		FROM providers p, (VALUES ('successful', 100), ('cancelled', 20), ('refunded', 3), ('failed', 1000), ('error', 2000), ('pending', 4000), ('initiated', 8000)) v (status, amount)
		WHERE p.name = 'paycell'`, shop.id); err != nil {
		t.Fatal(err)
	}
	filter := postgres.PaymentFilter{TenantID: &shop.id, Provider: flowProvider}
	totals, err := api.pg.PaymentTotalsByProvider(ctx, filter, 1, 0)
	want := postgres.PaymentTotals{Total: 7, Successful: 3, Failed: 2, Errors: 1, Volume: 123}
	if err != nil || totals[flowProvider] != want {
		t.Errorf("totals %+v, %v, want %+v", totals, err, want)
	}
	nobody := -1
	if totals, err := api.pg.PaymentTotalsByProvider(ctx, postgres.PaymentFilter{TenantID: &nobody}, 1, 0); err != nil || len(totals) != 0 {
		t.Errorf("a caller without a tenant reads %v, %v", totals, err)
	}
	// Most payments of the day ending without a verdict is what health reports as degraded.
	report := api.admin().do(http.MethodGet, "/v1/health/details", nil).want(t, http.StatusOK).data(t)
	if paycell := report["providers"].(map[string]any)[flowProvider].(map[string]any); paycell["error_rate"] == nil || paycell["error_rate"] == 0.0 {
		t.Errorf("paycell health without its error rate: %v", paycell)
	}
}

// A provider missing from LogTables would have no response time and no activity on the dashboard.
func TestLogTablesNameEveryProvider(t *testing.T) {
	registered := provider.GetAvailableProviders()
	slices.Sort(registered)
	if !slices.Equal(registered, postgres.LogTables) {
		t.Errorf("log tables %v, registered providers %v", postgres.LogTables, registered)
	}
}

func TestReportQueriesReportADatabaseError(t *testing.T) {
	api := newFlow(t)
	shop := api.newTenant()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	all := postgres.PaymentFilter{}
	for name, query := range map[string]func() error{
		"totals":         func() error { _, err := api.pg.PaymentTotalsByProvider(ended, all, 1, 0); return err },
		"active tenants": func() error { _, err := api.pg.ActiveTenants(ended, all, 1); return err },
		"daily":          func() error { _, err := api.pg.DailyPayments(ended, all, 2026, time.January); return err },
		"response times": func() error { _, err := api.pg.ResponseTimes(ended, all, 1, 0); return err },
		"activity":       func() error { _, err := api.pg.RecentActivity(ended, all, 1); return err },
		"by id":          func() error { _, err := api.pg.PaymentActivity(ended, shop.id, flowProvider, "x"); return err },
		"requests":       func() error { _, err := api.pg.RequestStats(ended, shop.id, flowProvider, 1); return err },
		"system":         func() error { _, err := api.pg.SearchSystemLogs(ended, nil); return err },
		"event":          func() error { return api.pg.LogSystemEvent(ended, postgres.SystemLog{}) },
		"tenants":        func() error { _, err := api.pg.GetAllTenants(ended); return err },
		"providers":      func() error { _, err := api.pg.GetActiveProviders(ended); return err },
	} {
		if err := query(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s on an ended request: %v", name, err)
		}
	}
	// The provider name becomes a table name, so an unknown one reaches no query.
	if rows, err := api.pg.PaymentActivity(ended, shop.id, "tenants", "x"); err != nil || len(rows) != 0 {
		t.Errorf("unknown provider: %v, %v", rows, err)
	}
}
