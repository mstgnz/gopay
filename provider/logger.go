package provider

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mstgnz/gopay/infra/config"
	"github.com/mstgnz/gopay/infra/conn"
	"github.com/mstgnz/gopay/infra/logger"
	"github.com/mstgnz/gopay/infra/postgres"
)

// Global cache instance for provider instances
var (
	globalProviderCache ProviderCache
	cacheOnce           sync.Once
)

// providerCacheTTL bounds how long a replica serves a tenant's provider config after it changed: a
// config write invalidates only the replica that handled it, and an edit made in the database none.
const providerCacheTTL = time.Minute

// GetProviderCache returns the global provider cache instance
func GetProviderCache() ProviderCache {
	cacheOnce.Do(func() {
		globalProviderCache = NewProviderCache(1000, providerCacheTTL)

		// Start cleanup goroutine for expired entries
		go func() {
			ticker := time.NewTicker(5 * providerCacheTTL) // drops entries of keys nobody asks for any more
			defer ticker.Stop()

			for range ticker.C {
				globalProviderCache.Cleanup()
			}
		}()
	})
	return globalProviderCache
}

// PaymentLogger handles database logging for payment operations
type PaymentLogger interface {
	LogRequest(ctx context.Context, tenantID int, providerName string, method, endpoint string, request any, userAgent, clientIP string) (int64, error)
	LogResponse(ctx context.Context, logID int64, response any, processingMs int64) error
	LogError(ctx context.Context, logID int64, errorCode, errorMsg string, processingMs int64) error
}

// DBPaymentLogger implements PaymentLogger interface using SQL database
type DBPaymentLogger struct {
	db *conn.DB
	// Track which provider table each log ID belongs to for efficient updates
	logProviderMap map[int64]string
	mapMutex       sync.RWMutex
}

// NewDBPaymentLogger creates a new database payment logger
func NewDBPaymentLogger(db *conn.DB) PaymentLogger {
	return &DBPaymentLogger{
		db:             db,
		logProviderMap: make(map[int64]string),
	}
}

// LogRequest logs the payment request to the appropriate provider table
func (l *DBPaymentLogger) LogRequest(ctx context.Context, tenantID int, providerName string, method, endpoint string, request any, userAgent, clientIP string) (int64, error) {
	if tenantID <= 0 {
		return 0, fmt.Errorf("invalid tenant ID: %d", tenantID)
	}

	// Convert request to map[string]any for sanitization
	var requestMap map[string]any
	requestBytes, err := json.Marshal(request)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal request: %w", err)
	}

	if err := json.Unmarshal(requestBytes, &requestMap); err != nil {
		return 0, fmt.Errorf("failed to unmarshal request to map: %w", err)
	}

	// Sanitize sensitive data before logging
	sanitizedRequest := postgres.SanitizeForLog(requestMap)

	// Marshal sanitized request
	requestJSON, err := json.Marshal(sanitizedRequest)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal sanitized request: %w", err)
	}

	paymentID, _ := requestMap["paymentId"].(string)
	amount, _ := requestMap["amount"].(float64)
	currency, _ := requestMap["currency"].(string)

	// Clean provider name to get actual table name (remove tenant prefix if present)
	tableName, err := l.getActualProviderName(providerName)
	if err != nil {
		return 0, fmt.Errorf("invalid provider name: %w", err)
	}

	query := fmt.Sprintf(`
		INSERT INTO %s (tenant_id, request, request_at, method, endpoint, payment_id, user_agent, client_ip, amount, currency)
		VALUES ($1, $2, NOW(), $3, $4, $5, $6, $7, $8, $9)
		RETURNING id
	`, tableName)

	var logID int64
	err = l.db.QueryRowContext(ctx, query, tenantID, string(requestJSON), method, endpoint, paymentID, userAgent, clientIP, amount, currency).Scan(&logID)
	if err != nil {
		return 0, fmt.Errorf("failed to log request to %s table: %w", tableName, err)
	}

	// Store the mapping for efficient updates later
	l.mapMutex.Lock()
	l.logProviderMap[logID] = tableName
	l.mapMutex.Unlock()

	return logID, nil
}

// LogResponse logs the payment response and updates the existing record
func (l *DBPaymentLogger) LogResponse(ctx context.Context, logID int64, response any, processingMs int64) error {
	return l.logResponse(ctx, logID, response, processingMs, "")
}

// logResponse is the shared implementation. errorCodeOverride lets LogError put its own
// error code on the row: the error payload is a plain map, so the *PaymentResponse type
// assertion below cannot recover it and error_code would otherwise stay empty.
func (l *DBPaymentLogger) logResponse(ctx context.Context, logID int64, response any, processingMs int64, errorCodeOverride string) error {
	// A row gets one answer and a failed write is not retried, so the mapping is spent on every path;
	// removing it only after a successful update leaked one entry per failure.
	l.mapMutex.Lock()
	tableName, exists := l.logProviderMap[logID]
	delete(l.logProviderMap, logID)
	l.mapMutex.Unlock()
	if !exists {
		return fmt.Errorf("no provider table mapping found for log ID: %d", logID)
	}

	// Convert response to map[string]any for sanitization
	var responseMap map[string]any
	responseBytes, err := json.Marshal(response)
	if err != nil {
		return fmt.Errorf("failed to marshal response: %w", err)
	}

	if err := json.Unmarshal(responseBytes, &responseMap); err != nil {
		return fmt.Errorf("failed to unmarshal response to map: %w", err)
	}

	// Sanitize sensitive data before logging
	sanitizedResponse := postgres.SanitizeForLog(responseMap)

	// Marshal sanitized response
	responseJSON, err := json.Marshal(sanitizedResponse)
	if err != nil {
		return fmt.Errorf("failed to marshal sanitized response: %w", err)
	}

	// Extract status and other fields from response if it's a PaymentResponse
	var status, errorCode string
	var amount float64
	var currency string
	var paymentID, transactionID string

	if resp, ok := response.(*PaymentResponse); ok {
		status = string(resp.Status)
		errorCode = resp.ErrorCode
		amount = resp.Amount
		currency = resp.Currency
		paymentID = resp.PaymentID
		transactionID = resp.TransactionID
	}

	if errorCodeOverride != "" {
		errorCode = errorCodeOverride
	}

	// Update the specific table directly instead of trying all tables.
	//
	// amount, currency and transaction_id keep their request-time values when the response
	// carries none. On the error path the response is a plain map, so those variables are
	// zero-valued and a straight assignment used to wipe what LogRequest had recorded.
	//
	// payment_id is deliberately NOT guarded the same way, even though it is wiped by the
	// same mechanism. That column is the lookup key for GetProviderRequestFromLogWithPaymentID
	// (below), which recursively scans every matching row and takes LIMIT 1 with no
	// ORDER BY. Populating it on error rows would enlarge that candidate set and can change
	// which row wins for the keys still read that way (Paycell msisdn, cardToken, savedCardId).
	// Restoring payment_id requires making that lookup deterministic first.
	query := fmt.Sprintf(`
		UPDATE %s
		SET response = $1, response_at = NOW(), status = $2, error_code = $3,
		    amount = COALESCE(NULLIF($4::numeric, 0), amount),
		    currency = COALESCE(NULLIF($5::varchar, ''), currency),
		    processing_ms = $6, payment_id = $7,
		    transaction_id = COALESCE(NULLIF($8::varchar, ''), transaction_id)
		WHERE id = $9
	`, tableName)

	// The provider call can use up the request deadline, and the outcome must still reach the row.
	writeCtx, cancel := afterProvider(ctx)
	defer cancel()
	result, err := l.db.ExecContext(writeCtx, query, string(responseJSON), status, errorCode, amount, currency, processingMs, paymentID, transactionID, logID)
	if err != nil {
		return fmt.Errorf("failed to update response in %s table for log ID %d: %w", tableName, logID, err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected for log ID %d: %w", logID, err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("no rows updated for log ID: %d in table: %s", logID, tableName)
	}

	return nil
}

// LogError logs error information for failed requests
func (l *DBPaymentLogger) LogError(ctx context.Context, logID int64, errorCode, errorMsg string, processingMs int64) error {
	errorResponse := map[string]any{
		"error":   true,
		"code":    errorCode,
		"message": errorMsg,
		"time":    time.Now(),
	}

	return l.logResponse(ctx, logID, errorResponse, processingMs, errorCode)
}

// getActualProviderName extracts the actual provider name from providers table
func (l *DBPaymentLogger) getActualProviderName(providerName string) (string, error) {
	query := `
		SELECT name FROM providers WHERE active = true AND name = $1
	`

	stmt, err := l.db.Prepare(query)
	if err != nil {
		return providerName, err
	}
	defer stmt.Close()

	rows, err := stmt.Query(providerName)
	if err != nil {
		return providerName, err
	}

	defer rows.Close()

	if !rows.Next() {
		return providerName, errors.New("provider not found")
	}

	return providerName, nil
}

func GetProvider(tenantID int, providerName, environment string) (PaymentProvider, error) {
	cache := GetProviderCache()

	// Try to get from cache first
	if cachedProvider := cache.Get(tenantID, providerName, environment); cachedProvider != nil {
		logger.Debug("Provider cache hit", logger.LogContext{
			Provider: providerName,
			Fields: map[string]any{
				"tenant_id":   tenantID,
				"environment": environment,
			},
		})
		// Hand out a copy, never the cached instance: the provider methods write per-request
		// state (logID, clientIP, msisdn) onto the struct.
		return cachedProvider.Clone(), nil
	}

	// Cache miss - load from database and initialize
	logger.Debug("Provider cache miss, loading from database", logger.LogContext{
		Provider: providerName,
		Fields: map[string]any{
			"tenant_id":   tenantID,
			"environment": environment,
		},
	})

	provider, err := loadProvider(tenantID, providerName, environment)
	if err != nil {
		return nil, err
	}

	// Store in cache for future use
	cache.Set(tenantID, providerName, environment, provider)

	logger.Debug("Provider cached successfully", logger.LogContext{
		Provider: providerName,
		Fields: map[string]any{
			"tenant_id":   tenantID,
			"environment": environment,
		},
	})

	// A copy here too: the cached instance is what every later hit clones, so a request writing
	// onto it would hand its logID and client IP to every request until the entry expires.
	return provider.Clone(), nil
}

// loadProvider is loadProviderFromDB; tests replace it to exercise the cache without a database.
var loadProvider = loadProviderFromDB

// TenantIDConfigKey names the tenant a provider instance serves in the config Initialize receives.
// loadProviderFromDB sets it; providers pass it to every log lookup by payment id.
const TenantIDConfigKey = "gopayTenantId"

// TenantIDFromConfig returns the tenant set under TenantIDConfigKey, or 0 when it is missing or not a
// positive number; a lookup with tenant 0 is refused.
func TenantIDFromConfig(conf map[string]string) int {
	id, err := strconv.Atoi(conf[TenantIDConfigKey])
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// loadProviderFromDB loads provider configuration from database and initializes it
func loadProviderFromDB(tenantID int, providerName, environment string) (PaymentProvider, error) {
	query := `
		SELECT tc.tenant_id, p.name as provider_name, tc.environment, tc.key, tc.value 
		FROM tenant_configs tc
		JOIN providers p ON tc.provider_id = p.id
		WHERE p.active = true AND p.name = $1 AND tc.environment = $2 AND tc.tenant_id = $3
		ORDER BY tc.tenant_id, p.name, tc.key
	`

	rows, err := config.App().DB.Query(query, providerName, environment, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to query tenant configs: %w", err)
	}
	defer rows.Close()

	configs := make(map[string]string)
	var foundRows bool

	for rows.Next() {
		foundRows = true
		var tenantID int
		var providerName, environment, key, value string
		if err := rows.Scan(&tenantID, &providerName, &environment, &key, &value); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		configs[key] = value
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating rows: %w", err)
	}

	if !foundRows {
		return nil, fmt.Errorf("no configuration found for tenant: %d, provider: %s, environment: %s", tenantID, providerName, environment)
	}

	// Add environment to configs map (critical fix!)
	configs["environment"] = environment
	// Set after the stored rows, so a stored key of the same name cannot move the instance to another tenant.
	configs[TenantIDConfigKey] = strconv.Itoa(tenantID)

	// Get provider factory from registry
	providerFactory, err := Get(providerName)
	if err != nil {
		return nil, fmt.Errorf("failed to get provider factory for %s: %w", providerName, err)
	}

	// Create and initialize provider
	provider := providerFactory()
	if err := provider.Initialize(configs); err != nil {
		return nil, fmt.Errorf("failed to initialize provider %s: %w", providerName, err)
	}

	return provider, nil
}

// StructToMap converts any struct or value to map[string]any via JSON marshaling
func StructToMap(v any) (map[string]any, error) {
	if m, ok := v.(map[string]any); ok {
		return m, nil
	}

	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal to JSON: %w", err)
	}

	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("failed to unmarshal to map: %w", err)
	}

	return m, nil
}

func AddProviderRequestToClientRequest(providerName, keyName string, providerRequest map[string]any, logID int64) error {
	providerRequestMap := postgres.SanitizeForLog(providerRequest)
	providerRequestBytes, err := json.Marshal(providerRequestMap)
	if err != nil {
		return fmt.Errorf("failed to marshal sanitized provider request: %w", err)
	}

	// Single atomic statement instead of SELECT + unmarshal + marshal + UPDATE. The old
	// read-modify-write pattern lost updates whenever two appends ran against the same log row
	// at the same time: with 3 API instances and several provider calls sharing one logID
	// (getThreeDSession, provisionAll, inquire ... all writing into the same row), two callers
	// could read the same snapshot and the last UPDATE would drop the other's key. jsonb_set
	// under PostgreSQL row-level locking serializes the writes, so each key survives.
	query := fmt.Sprintf(
		`UPDATE %s SET request = jsonb_set(COALESCE(request, '{}'::jsonb), ARRAY[$1], $2::jsonb, true) WHERE id = $3`,
		providerName,
	)
	if _, err := config.App().DB.Exec(query, keyName, string(providerRequestBytes), logID); err != nil {
		return fmt.Errorf("failed to update log: %w", err)
	}

	return nil
}

// ErrNoTenant is returned by a log lookup asked without a tenant: it would read every tenant's rows.
var ErrNoTenant = errors.New("log lookup without a tenant")

// GetProviderRequestFromLogWithPaymentID returns the first value of key at any depth in the tenant's
// log rows of the payment. 3D callback rows are skipped: the payer posts the callback and could plant
// the key there, before CallbackFormKey at the top level and since then under it.
func GetProviderRequestFromLogWithPaymentID(tenantID int, providerName string, paymentID string, key string) (string, error) {
	if tenantID <= 0 {
		return "", ErrNoTenant
	}
	query := fmt.Sprintf(`
		WITH RECURSIVE json_tree AS (
			SELECT key, value
			FROM %s, jsonb_each(request)
			WHERE tenant_id = $4 AND payment_id = $1 AND endpoint IS DISTINCT FROM $3

			UNION ALL

			SELECT e.key, e.value
			FROM json_tree jt,
				jsonb_each(jt.value) e
			WHERE jsonb_typeof(jt.value) = 'object'
		)
		SELECT value::text
		FROM json_tree
		WHERE key = $2
		LIMIT 1;
	`, providerName)

	var result string
	err := config.App().DB.QueryRow(query, paymentID, key, Complete3DEndpoint, tenantID).Scan(&result)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("key %s not found", key)
		}
		return "", fmt.Errorf("failed to find key in JSON: %w", err)
	}

	result = strings.ReplaceAll(result, `"`, "")

	return result, nil
}

// ErrLogValueNotFound means no log row for the payment holds the value; any other error means
// the lookup itself failed and says nothing about the payment.
var ErrLogValueNotFound = errors.New("not found")

// GetPaymentRequestObjectFromLog returns the JSON text of the object request->key from the most
// recent log row of paymentID, its 3D callback rows included (see GetPaymentNestedRequestValueFromLog).
// Reading the object whole keeps its fields from one row. Only an object matches: a callback row holds
// the payer's form fields as strings, under CallbackFormKey or (rows logged before it) at the top
// level, so a payer cannot supply one.
func GetPaymentRequestObjectFromLog(tenantID int, providerName, paymentID, key string) (string, error) {
	if tenantID <= 0 {
		return "", ErrNoTenant
	}
	where, args := paymentRows(tenantID, true, []any{paymentID, key})
	query := fmt.Sprintf(`
		SELECT request ->> $2
		FROM %s
		WHERE %s AND jsonb_typeof(request -> $2) = 'object'
		ORDER BY id DESC
		LIMIT 1;
	`, providerName, where)

	var result sql.NullString
	err := config.App().DB.QueryRow(query, args...).Scan(&result)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("key %s %w", key, ErrLogValueNotFound)
		}
		return "", fmt.Errorf("failed to find key in JSON: %w", err)
	}
	if !result.Valid {
		return "", fmt.Errorf("key %s %w", key, ErrLogValueNotFound)
	}

	return result.String, nil
}

// paymentRows selects the tenant's log rows of a payment by payment_id, passed as $1; tenantID is
// appended to args as the next placeholder. withCallback adds its 3D callback rows by
// request->>'paymentId', because LogError blanks payment_id when a callback fails; Complete3DEndpoint
// is then appended after it.
func paymentRows(tenantID int, withCallback bool, args []any) (string, []any) {
	args = append(args, tenantID)
	tenant := len(args)
	if !withCallback {
		return fmt.Sprintf(`tenant_id = $%d AND payment_id = $1`, tenant), args
	}
	args = append(args, Complete3DEndpoint)
	return fmt.Sprintf(`tenant_id = $%d AND (payment_id = $1 OR (endpoint = $%d AND request ->> 'paymentId' = $1))`, tenant, len(args)), args
}

// Complete3DEndpoint is the endpoint recorded on a 3D callback's log row.
const Complete3DEndpoint = "/payment/3d/complete"

// CallbackFormKey holds, on a 3D callback's log row, the fields the payer's browser posted.
const CallbackFormKey = "callbackForm"

// Start3DEndpoint is the endpoint recorded on a 3D payment start's log row.
const Start3DEndpoint = "/payment/3d"

// LoggedOutcome is GoPay's answer to a request as its log row recorded it.
type LoggedOutcome struct {
	Status    string
	ErrorCode string
	Message   string
}

// GetThreeDStartOutcome returns the logged answer of the newest 3D start row for paymentID. LogResponse
// sets payment_id from the answer, so a start that ended in a Go error (payment_id blanked) is not found.
func GetThreeDStartOutcome(ctx context.Context, tenantID int, providerName, paymentID string) (LoggedOutcome, error) {
	return loggedOutcome(ctx, tenantID, providerName, Start3DEndpoint, "3D start", paymentID)
}

// GetThreeDCompleteOutcome returns the logged answer of the newest 3D callback row for paymentID.
// Like the start, a callback that ended in a Go error has payment_id blanked and is not found.
func GetThreeDCompleteOutcome(ctx context.Context, tenantID int, providerName, paymentID string) (LoggedOutcome, error) {
	return loggedOutcome(ctx, tenantID, providerName, Complete3DEndpoint, "3D callback", paymentID)
}

func loggedOutcome(ctx context.Context, tenantID int, providerName, endpoint, label, paymentID string) (LoggedOutcome, error) {
	if tenantID <= 0 {
		return LoggedOutcome{}, ErrNoTenant
	}
	query := fmt.Sprintf(`
		SELECT COALESCE(status, ''), COALESCE(error_code, ''), COALESCE(response ->> 'message', '')
		FROM %s
		WHERE tenant_id = $3 AND endpoint = $1 AND payment_id = $2
		ORDER BY id DESC
		LIMIT 1;
	`, providerName)

	var out LoggedOutcome
	err := config.App().DB.QueryRowContext(ctx, query, endpoint, paymentID, tenantID).Scan(&out.Status, &out.ErrorCode, &out.Message)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return LoggedOutcome{}, fmt.Errorf("%s %w", label, ErrLogValueNotFound)
		}
		return LoggedOutcome{}, fmt.Errorf("failed to find %s log: %w", label, err)
	}
	return out, nil
}

// GetThreeDCallbackRequest returns the request JSON of the newest 3D callback row for paymentID.
// It matches request->>'paymentId', not the payment_id column, because LogError blanks that column
// when the callback fails.
func GetThreeDCallbackRequest(tenantID int, providerName, paymentID string) (string, error) {
	if tenantID <= 0 {
		return "", ErrNoTenant
	}
	query := fmt.Sprintf(`
		SELECT request::text
		FROM %s
		WHERE tenant_id = $3 AND endpoint = $1 AND request ->> 'paymentId' = $2
		ORDER BY id DESC
		LIMIT 1;
	`, providerName)

	var result string
	err := config.App().DB.QueryRow(query, Complete3DEndpoint, paymentID, tenantID).Scan(&result)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("3D callback %w", ErrLogValueNotFound)
		}
		return "", fmt.Errorf("failed to find 3D callback log: %w", err)
	}

	return result, nil
}

// GetProviderNestedRequestValueFromLog retrieves a value from a specific nested object
// (parentKey -> childKey) of the request log for a given paymentID. Unlike the recursive
// GetProviderRequestFromLogWithPaymentID, this targets one exact JSON path, so a key name
// that repeats across sub-objects (e.g. referenceNumber exists in both providerProvisionRequest
// and providerInquireRequest) cannot shadow the intended value. When several log rows share the
// paymentID, the most recent row that actually contains the path wins.
func GetProviderNestedRequestValueFromLog(tenantID int, providerName, paymentID, parentKey, childKey string) (string, error) {
	return nestedRequestValueFromLog(tenantID, providerName, paymentID, parentKey, childKey, false)
}

// GetPaymentNestedRequestValueFromLog is GetProviderNestedRequestValueFromLog that also reads the
// payment's 3D callback rows. A provision sent from a callback that then failed is logged only on that
// row, whose payment_id LogError blanked; without it status, cancel and refund cannot find the provision.
func GetPaymentNestedRequestValueFromLog(tenantID int, providerName, paymentID, parentKey, childKey string) (string, error) {
	return nestedRequestValueFromLog(tenantID, providerName, paymentID, parentKey, childKey, true)
}

func nestedRequestValueFromLog(tenantID int, providerName, paymentID, parentKey, childKey string, withCallback bool) (string, error) {
	if tenantID <= 0 {
		return "", ErrNoTenant
	}
	where, args := paymentRows(tenantID, withCallback, []any{paymentID, parentKey, childKey})
	query := fmt.Sprintf(`
		SELECT request -> $2 ->> $3
		FROM %s
		WHERE %s AND request -> $2 ->> $3 IS NOT NULL
		ORDER BY id DESC
		LIMIT 1;
	`, providerName, where)

	var result sql.NullString
	err := config.App().DB.QueryRow(query, args...).Scan(&result)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("nested key %s.%s %w", parentKey, childKey, ErrLogValueNotFound)
		}
		return "", fmt.Errorf("failed to find nested key in JSON: %w", err)
	}
	if !result.Valid {
		return "", fmt.Errorf("nested key %s.%s %w", parentKey, childKey, ErrLogValueNotFound)
	}

	return result.String, nil
}

// ErrUnknownProvider is returned when a log query names a provider that is not registered.
var ErrUnknownProvider = errors.New("unknown provider")

// logTable admits a provider name as a table name only if it is a registered provider. The
// name arrives from the URL and is interpolated into SQL, where a placeholder cannot stand in
// for a table, so this allowlist is the only thing keeping it out of the query text. The name
// is lowercased first: Postgres folded "/v1/logs/Paycell" to the paycell table before the
// allowlist existed, and that request must keep working.
func logTable(providerName string) (string, error) {
	name := strings.ToLower(providerName)
	if _, err := Get(name); err != nil {
		return "", fmt.Errorf("%w: %q", ErrUnknownProvider, providerName)
	}
	return name, nil
}

// ProviderSpecificLogger implements LoggerInterface for provider-specific tables
type ProviderSpecificLogger struct {
	db *conn.DB
}

// NewProviderSpecificLogger creates a new provider-specific logger
func NewProviderSpecificLogger(db *conn.DB) *ProviderSpecificLogger {
	return &ProviderSpecificLogger{db: db}
}

// SearchLogs searches logs in provider-specific tables
func (l *ProviderSpecificLogger) SearchLogs(ctx context.Context, tenantID, provider string, query map[string]any) ([]postgres.PaymentLog, error) {
	provider, err := logTable(provider)
	if err != nil {
		return nil, err
	}
	tenantIDInt, err := strconv.Atoi(tenantID)
	if err != nil {
		return nil, fmt.Errorf("invalid tenant ID: %w", err)
	}

	// Build query with filters
	querySQL := fmt.Sprintf(`
		SELECT id, tenant_id, request, response, request_at, response_at, 
		       method, endpoint, payment_id, transaction_id, amount, currency, 
		       status, error_code, processing_ms, user_agent, client_ip
		FROM %s
		WHERE tenant_id = $1
	`, provider)

	args := []any{tenantIDInt}
	argIndex := 2

	// Add payment ID filter if in query
	if paymentID, ok := extractPaymentIDFromQuery(query); ok && paymentID != "" {
		querySQL += fmt.Sprintf(" AND (payment_id = $%d OR request::text ILIKE $%d)", argIndex, argIndex+1)
		args = append(args, paymentID, "%"+paymentID+"%")
		argIndex += 2
	}

	// Add status filter if in query
	if status, ok := extractStatusFromQuery(query); ok && status != "" {
		querySQL += fmt.Sprintf(" AND status = $%d", argIndex)
		args = append(args, status)
		//nolint:gosec
		argIndex++
	}

	// Add error filter if in query
	if shouldFilterErrors(query) {
		querySQL += " AND error_code IS NOT NULL"
	}

	// Add time range filter if in query
	if hours, ok := extractTimeRangeFromQuery(query); ok && hours > 0 {
		querySQL += fmt.Sprintf(" AND request_at >= NOW() - INTERVAL '%d hours'", hours)
	}

	querySQL += " ORDER BY request_at DESC LIMIT 100"

	rows, err := l.db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to search logs: %w", err)
	}
	defer rows.Close()

	return l.scanPaymentLogs(rows, provider)
}

// GetPaymentLogs retrieves logs for a specific payment ID
func (l *ProviderSpecificLogger) GetPaymentLogs(ctx context.Context, tenantID, provider, paymentID string) ([]postgres.PaymentLog, error) {
	provider, err := logTable(provider)
	if err != nil {
		return nil, err
	}
	tenantIDInt, err := strconv.Atoi(tenantID)
	if err != nil {
		return nil, fmt.Errorf("invalid tenant ID: %w", err)
	}

	query := fmt.Sprintf(`
		SELECT id, tenant_id, request, response, request_at, response_at, 
		       method, endpoint, payment_id, transaction_id, amount, currency, 
		       status, error_code, processing_ms, user_agent, client_ip
		FROM %s
		WHERE tenant_id = $1 AND (payment_id = $2 OR request::text ILIKE $3)
		ORDER BY request_at DESC
	`, provider)

	rows, err := l.db.QueryContext(ctx, query, tenantIDInt, paymentID, "%"+paymentID+"%")
	if err != nil {
		return nil, fmt.Errorf("failed to get payment logs: %w", err)
	}
	defer rows.Close()

	return l.scanPaymentLogs(rows, provider)
}

// GetRecentErrorLogs retrieves recent error logs for a provider
func (l *ProviderSpecificLogger) GetRecentErrorLogs(ctx context.Context, tenantID, provider string, hours int) ([]postgres.PaymentLog, error) {
	provider, err := logTable(provider)
	if err != nil {
		return nil, err
	}
	tenantIDInt, err := strconv.Atoi(tenantID)
	if err != nil {
		return nil, fmt.Errorf("invalid tenant ID: %w", err)
	}

	query := fmt.Sprintf(`
		SELECT id, tenant_id, request, response, request_at, response_at, 
		       method, endpoint, payment_id, transaction_id, amount, currency, 
		       status, error_code, processing_ms, user_agent, client_ip
		FROM %s
		WHERE tenant_id = $1 AND error_code IS NOT NULL 
		AND request_at >= NOW() - INTERVAL '%d hours'
		ORDER BY request_at DESC
		LIMIT 100
	`, provider, hours)

	rows, err := l.db.QueryContext(ctx, query, tenantIDInt)
	if err != nil {
		return nil, fmt.Errorf("failed to get error logs: %w", err)
	}
	defer rows.Close()

	return l.scanPaymentLogs(rows, provider)
}

// GetProviderStats retrieves provider statistics
func (l *ProviderSpecificLogger) GetProviderStats(ctx context.Context, tenantID, provider string, hours int) (map[string]any, error) {
	provider, err := logTable(provider)
	if err != nil {
		return nil, err
	}
	tenantIDInt, err := strconv.Atoi(tenantID)
	if err != nil {
		return nil, fmt.Errorf("invalid tenant ID: %w", err)
	}

	query := fmt.Sprintf(`
		SELECT 
			COUNT(*) as total_requests,
			COUNT(CASE WHEN status = 'success' THEN 1 END) as success_count,
			COUNT(CASE WHEN error_code IS NOT NULL THEN 1 END) as error_count,
			AVG(processing_ms) as avg_processing_ms,
			SUM(amount) as total_amount
		FROM %s
		WHERE tenant_id = $1 
		AND request_at >= NOW() - INTERVAL '%d hours'
	`, provider, hours)

	var stats struct {
		TotalRequests   int      `json:"total_requests"`
		SuccessCount    int      `json:"success_count"`
		ErrorCount      int      `json:"error_count"`
		AvgProcessingMs *float64 `json:"avg_processing_ms"`
		TotalAmount     *float64 `json:"total_amount"`
	}

	err = l.db.QueryRowContext(ctx, query, tenantIDInt).Scan(
		&stats.TotalRequests,
		&stats.SuccessCount,
		&stats.ErrorCount,
		&stats.AvgProcessingMs,
		&stats.TotalAmount,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get provider stats: %w", err)
	}

	result := map[string]any{
		"total_requests": stats.TotalRequests,
		"success_count":  stats.SuccessCount,
		"error_count":    stats.ErrorCount,
		"success_rate":   0.0,
	}

	if stats.TotalRequests > 0 {
		result["success_rate"] = float64(stats.SuccessCount) / float64(stats.TotalRequests) * 100
	}

	if stats.AvgProcessingMs != nil {
		result["avg_processing_ms"] = *stats.AvgProcessingMs
	}

	if stats.TotalAmount != nil {
		result["total_amount"] = *stats.TotalAmount
	}

	return result, nil
}

// scanPaymentLogs scans database rows into PaymentLog structs
func (l *ProviderSpecificLogger) scanPaymentLogs(rows *sql.Rows, provider string) ([]postgres.PaymentLog, error) {
	var logs []postgres.PaymentLog
	for rows.Next() {
		var log postgres.PaymentLog
		var requestJSON, responseJSON sql.NullString
		var responseAt sql.NullTime
		var method, endpoint, paymentID, transactionID, currency, status, errorCode, userAgent, clientIP sql.NullString
		var amount sql.NullFloat64
		var processingMs sql.NullInt64

		err := rows.Scan(
			&log.ID,
			&log.TenantID,
			&requestJSON,
			&responseJSON,
			&log.Timestamp,
			&responseAt,
			&method,
			&endpoint,
			&paymentID,
			&transactionID,
			&amount,
			&currency,
			&status,
			&errorCode,
			&processingMs,
			&userAgent,
			&clientIP,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan payment log row: %w", err)
		}

		log.Provider = provider
		log.Method = method.String
		log.Endpoint = endpoint.String
		log.UserAgent = userAgent.String
		log.ClientIP = clientIP.String
		log.ProcessingMs = processingMs.Int64

		// Parse JSON fields
		if requestJSON.Valid {
			if err := json.Unmarshal([]byte(requestJSON.String), &log.Request); err != nil {
				log.Request = map[string]any{"raw": requestJSON.String}
			}
		}

		if responseJSON.Valid {
			if err := json.Unmarshal([]byte(responseJSON.String), &log.Response); err != nil {
				log.Response = map[string]any{"raw": responseJSON.String}
			}
		}

		// Set payment info
		log.PaymentInfo = &postgres.PaymentInfo{
			PaymentID: paymentID.String,
			Amount:    amount.Float64,
			Currency:  currency.String,
			Status:    status.String,
		}

		// Set error info
		if errorCode.Valid {
			log.Error = &postgres.ErrorInfo{
				Code:    errorCode.String,
				Message: errorCode.String,
			}
		}

		logs = append(logs, log)
	}

	return logs, rows.Err()
}

// Helper functions to extract information from query map
func extractPaymentIDFromQuery(query map[string]any) (string, bool) {
	if match, ok := query["match"].(map[string]any); ok {
		if paymentID, ok := match["payment_info.payment_id"].(string); ok {
			return paymentID, true
		}
	}
	return "", false
}

func extractStatusFromQuery(query map[string]any) (string, bool) {
	if match, ok := query["match"].(map[string]any); ok {
		if status, ok := match["payment_info.status"].(string); ok {
			return status, true
		}
	}
	if boolQuery, ok := query["bool"].(map[string]any); ok {
		if must, ok := boolQuery["must"].([]map[string]any); ok {
			for _, condition := range must {
				if match, ok := condition["match"].(map[string]any); ok {
					if status, ok := match["payment_info.status"].(string); ok {
						return status, true
					}
				}
			}
		}
	}
	return "", false
}

func shouldFilterErrors(query map[string]any) bool {
	if exists, ok := query["exists"].(map[string]any); ok {
		if field, ok := exists["field"].(string); ok && field == "error.code" {
			return true
		}
	}
	if boolQuery, ok := query["bool"].(map[string]any); ok {
		if must, ok := boolQuery["must"].([]map[string]any); ok {
			for _, condition := range must {
				if exists, ok := condition["exists"].(map[string]any); ok {
					if field, ok := exists["field"].(string); ok && field == "error.code" {
						return true
					}
				}
			}
		}
	}
	return false
}

func extractTimeRangeFromQuery(query map[string]any) (int, bool) {
	if rangeQuery, ok := query["range"].(map[string]any); ok {
		if timestamp, ok := rangeQuery["timestamp"].(map[string]any); ok {
			if gte, ok := timestamp["gte"].(string); ok {
				// Parse "now-24h" format
				if strings.HasPrefix(gte, "now-") && strings.HasSuffix(gte, "h") {
					hoursStr := strings.TrimSuffix(strings.TrimPrefix(gte, "now-"), "h")
					if hours, err := strconv.Atoi(hoursStr); err == nil {
						return hours, true
					}
				}
			}
		}
	}
	if boolQuery, ok := query["bool"].(map[string]any); ok {
		if must, ok := boolQuery["must"].([]map[string]any); ok {
			for _, condition := range must {
				if hours, ok := extractTimeRangeFromQuery(condition); ok {
					return hours, true
				}
			}
		}
	}
	return 0, false
}
