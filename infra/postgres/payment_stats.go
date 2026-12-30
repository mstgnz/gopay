package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// LogTables are the provider log tables, one per registered provider and named after it. A name from a
// request becomes a table name in SQL only if it is in here.
var LogTables = []string{
	"akbank", "iyzico", "nkolay", "ozanpay", "papara", "paycell",
	"payten", "paytr", "payu", "stripe", "yapikredi", "ziraat",
}

// PaymentFilter narrows a report. The zero value of a field means all.
type PaymentFilter struct {
	TenantID    *int
	Provider    string
	Environment string
}

func (f PaymentFilter) logTables() []string {
	if f.Provider == "" {
		return LogTables
	}
	if name := strings.ToLower(f.Provider); slices.Contains(LogTables, name) {
		return []string{name}
	}
	return nil
}

// PaymentTotals counts payments, not requests: one payment writes many log rows (start, callback,
// status polls), and a 3D start is logged as successful before the payer pays.
type PaymentTotals struct {
	Total int
	// Successful payments took the money, those cancelled or refunded later included.
	Successful int
	// Failed is a refusal or an error; Errors is the part that ended without the provider's verdict.
	Failed int
	Errors int
	Volume float64 // amount of the successful payments
}

const (
	paymentSucceeded = `y.status IN ('successful', 'cancelled', 'refunded')`
	paymentFailed    = `y.status IN ('failed', 'error')`

	// paymentScope takes PaymentFilter.args.
	paymentScope = `FROM payments y JOIN providers p ON p.id = y.provider_id
		WHERE ($1::int IS NULL OR y.tenant_id = $1) AND ($2 = '' OR p.name = $2) AND ($3 = '' OR y.environment = $3)`

	// logOutcome reads one log row. The status column is empty for answers that are not payments
	// (refunds) and for errors, so those are read from the answer and the error code.
	logOutcome = `CASE
		WHEN status IN ('successful', 'cancelled', 'refunded') THEN 'success'
		WHEN status IN ('pending', 'processing') THEN 'processing'
		WHEN status = 'failed' OR error_code <> '' OR response ->> 'success' = 'false' THEN 'failed'
		WHEN response ->> 'success' = 'true' THEN 'success'
		ELSE 'processing' END`
)

func (f PaymentFilter) args() []any {
	return []any{f.TenantID, strings.ToLower(f.Provider), f.Environment}
}

// PaymentTotalsByProvider counts the payments started in the hours before hoursAgo, per provider.
func (l *Logger) PaymentTotalsByProvider(ctx context.Context, f PaymentFilter, hours, hoursAgo int) (map[string]PaymentTotals, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT p.name, count(*), count(*) FILTER (WHERE `+paymentSucceeded+`), count(*) FILTER (WHERE `+paymentFailed+`),
			count(*) FILTER (WHERE y.status = 'error'), COALESCE(sum(y.amount) FILTER (WHERE `+paymentSucceeded+`), 0)::float8
		`+paymentScope+`
			AND y.created_at >= now() - make_interval(hours => $4) AND y.created_at < now() - make_interval(hours => $5)
		GROUP BY p.name`, append(f.args(), hours+hoursAgo, hoursAgo)...)
	if err != nil {
		return nil, fmt.Errorf("failed to count payments: %w", err)
	}
	defer func() { _ = rows.Close() }()

	totals := map[string]PaymentTotals{}
	for rows.Next() {
		var name string
		var t PaymentTotals
		if err := rows.Scan(&name, &t.Total, &t.Successful, &t.Failed, &t.Errors, &t.Volume); err != nil {
			return nil, fmt.Errorf("failed to scan payment totals: %w", err)
		}
		totals[name] = t
	}
	return totals, rows.Err()
}

// ActiveTenants counts the tenants that started a payment in the last hours.
func (l *Logger) ActiveTenants(ctx context.Context, f PaymentFilter, hours int) (int, error) {
	var n int
	err := l.db.QueryRowContext(ctx, `SELECT count(DISTINCT y.tenant_id) `+paymentScope+`
		AND y.created_at >= now() - make_interval(hours => $4)`, append(f.args(), hours)...).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("failed to count active tenants: %w", err)
	}
	return n, nil
}

// DayTotals are one day's payments.
type DayTotals struct {
	Successful, Failed int
	Volume             float64
}

// DailyPayments counts a month's payments by day of the month (1-31), in the database's time zone.
func (l *Logger) DailyPayments(ctx context.Context, f PaymentFilter, year int, month time.Month) (map[int]DayTotals, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT extract(day FROM y.created_at)::int, count(*) FILTER (WHERE `+paymentSucceeded+`),
			count(*) FILTER (WHERE `+paymentFailed+`), COALESCE(sum(y.amount) FILTER (WHERE `+paymentSucceeded+`), 0)::float8
		`+paymentScope+`
			AND y.created_at >= make_date($4, $5, 1) AND y.created_at < make_date($4, $5, 1) + interval '1 month'
		GROUP BY 1`, append(f.args(), year, int(month))...)
	if err != nil {
		return nil, fmt.Errorf("failed to count daily payments: %w", err)
	}
	defer func() { _ = rows.Close() }()

	days := map[int]DayTotals{}
	for rows.Next() {
		var day int
		var d DayTotals
		if err := rows.Scan(&day, &d.Successful, &d.Failed, &d.Volume); err != nil {
			return nil, fmt.Errorf("failed to scan daily payments: %w", err)
		}
		days[day] = d
	}
	return days, rows.Err()
}

// ResponseTime is how long GoPay took to answer a provider's requests.
type ResponseTime struct {
	Requests int
	AvgMs    float64
}

// ResponseTimes averages the requests answered in the hours before hoursAgo, per provider. The log
// tables do not store the environment, so that filter does not apply.
func (l *Logger) ResponseTimes(ctx context.Context, f PaymentFilter, hours, hoursAgo int) (map[string]ResponseTime, error) {
	times := map[string]ResponseTime{}
	for _, table := range f.logTables() {
		var t ResponseTime
		err := l.db.QueryRowContext(ctx, `
			SELECT count(processing_ms), COALESCE(avg(processing_ms), 0)::float8 FROM `+table+`
			WHERE ($1::int IS NULL OR tenant_id = $1)
				AND request_at >= now() - make_interval(hours => $2) AND request_at < now() - make_interval(hours => $3)`,
			f.TenantID, hours+hoursAgo, hoursAgo).Scan(&t.Requests, &t.AvgMs)
		if err != nil {
			return nil, fmt.Errorf("failed to average %s response times: %w", table, err)
		}
		if t.Requests > 0 {
			times[table] = t
		}
	}
	return times, nil
}

// Activity is one logged request.
type Activity struct {
	Provider  string
	TenantID  int
	PaymentID string
	Refund    bool
	Outcome   string // success, failed or processing
	Amount    float64
	Endpoint  string
	// Environment comes from the logged request, or from the payment it belongs to; empty if neither names it.
	Environment string
	Request     string
	Response    string
	At          time.Time
	Age         time.Duration
}

// RecentActivity returns the newest requests with an amount of the last 24 hours, newest first.
func (l *Logger) RecentActivity(ctx context.Context, f PaymentFilter, limit int) ([]Activity, error) {
	var all []Activity
	for _, table := range f.logTables() {
		found, err := l.activities(ctx, table, `($1::int IS NULL OR tenant_id = $1) AND request_at >= now() - interval '24 hours'
			AND payment_id IS NOT NULL AND amount > 0 AND ($3 = '' OR environment = $3)
			ORDER BY request_at DESC LIMIT $2`, f.TenantID, limit, f.Environment)
		if err != nil {
			return nil, err
		}
		all = append(all, found...)
	}
	slices.SortStableFunc(all, func(a, b Activity) int { return b.At.Compare(a.At) })
	return all[:min(limit, len(all))], nil
}

// PaymentActivity returns the logged requests that carry a tenant's payment id, newest first; none for
// an unknown provider. Refund rows have no payment id, so they are missing.
func (l *Logger) PaymentActivity(ctx context.Context, tenantID int, provider, paymentID string) ([]Activity, error) {
	tables := PaymentFilter{Provider: provider}.logTables()
	if provider == "" || len(tables) == 0 {
		return nil, nil
	}
	return l.activities(ctx, tables[0], `tenant_id = $1 AND payment_id = $2 ORDER BY request_at DESC`, tenantID, paymentID)
}

func (l *Logger) activities(ctx context.Context, table, where string, args ...any) ([]Activity, error) {
	// The age is taken in SQL: request_at has no time zone, and Go would read it as UTC.
	rows, err := l.db.QueryContext(ctx, `
		SELECT tenant_id, COALESCE(payment_id, ''), COALESCE(endpoint, '') LIKE '%refund%', `+logOutcome+`,
			COALESCE(amount, 0)::float8, COALESCE(endpoint, ''),
			environment, COALESCE(request::text, ''), COALESCE(response::text, ''),
			request_at, extract(epoch FROM now() - request_at)::float8
		FROM `+table+` r CROSS JOIN LATERAL (SELECT COALESCE(NULLIF(r.request ->> 'environment', ''), (
			SELECT y.environment FROM payments y JOIN providers p ON p.id = y.provider_id
			WHERE p.name = '`+table+`' AND y.tenant_id = r.tenant_id AND y.provider_payment_id = r.payment_id
			ORDER BY y.id DESC LIMIT 1), '') AS environment) e
		WHERE `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s activity: %w", table, err)
	}
	defer func() { _ = rows.Close() }()

	var out []Activity
	for rows.Next() {
		a := Activity{Provider: table}
		var age float64
		if err := rows.Scan(&a.TenantID, &a.PaymentID, &a.Refund, &a.Outcome, &a.Amount, &a.Endpoint,
			&a.Environment, &a.Request, &a.Response, &a.At, &age); err != nil {
			return nil, fmt.Errorf("failed to scan %s activity: %w", table, err)
		}
		a.Age = time.Duration(age * float64(time.Second))
		out = append(out, a)
	}
	return out, rows.Err()
}

// LogRequestStats counts a provider's logged requests by outcome for one tenant.
type LogRequestStats struct {
	Total, Successful, Failed int
	AvgMs, Amount             *float64
}

// RequestStats counts the log rows of table, a name the caller has checked against the registered providers.
func (l *Logger) RequestStats(ctx context.Context, tenantID int, table string, hours int) (LogRequestStats, error) {
	var s LogRequestStats
	err := l.db.QueryRowContext(ctx, `
		SELECT count(*), count(*) FILTER (WHERE outcome = 'success'), count(*) FILTER (WHERE outcome = 'failed'),
			avg(processing_ms)::float8, sum(amount)::float8
		FROM (SELECT `+logOutcome+` AS outcome, processing_ms, amount FROM `+table+`
			WHERE tenant_id = $1 AND request_at >= now() - make_interval(hours => $2)) r`, tenantID, hours).
		Scan(&s.Total, &s.Successful, &s.Failed, &s.AvgMs, &s.Amount)
	if err != nil {
		return s, fmt.Errorf("failed to count %s requests: %w", table, err)
	}
	return s, nil
}
