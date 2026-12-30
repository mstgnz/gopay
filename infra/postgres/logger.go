package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	_ "github.com/lib/pq"
	"github.com/mstgnz/gopay/infra/conn"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// PaymentLog represents a structured payment log entry
type PaymentLog struct {
	ID           int64          `json:"id,omitempty"`
	Timestamp    time.Time      `json:"timestamp"`
	TenantID     int            `json:"tenant_id,omitempty"`
	Provider     string         `json:"provider"`
	Method       string         `json:"method"`
	Endpoint     string         `json:"endpoint"`
	RequestID    string         `json:"request_id"`
	UserAgent    string         `json:"user_agent,omitempty"`
	ClientIP     string         `json:"client_ip,omitempty"`
	Request      map[string]any `json:"request"`
	Response     map[string]any `json:"response"`
	PaymentInfo  *PaymentInfo   `json:"payment_info,omitempty"`
	Error        *ErrorInfo     `json:"error,omitempty"`
	ProcessingMs int64          `json:"processing_ms"`
}

// PaymentInfo represents payment-specific information
type PaymentInfo struct {
	PaymentID     string  `json:"payment_id,omitempty"`
	Amount        float64 `json:"amount,omitempty"`
	Currency      string  `json:"currency,omitempty"`
	CustomerEmail string  `json:"customer_email,omitempty"`
	Status        string  `json:"status,omitempty"`
	Use3D         bool    `json:"use_3d,omitempty"`
}

// ErrorInfo represents error details
type ErrorInfo struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// SystemLog represents a structured system log entry
type SystemLog struct {
	ID        int64          `json:"id,omitempty"`
	Level     string         `json:"level"`
	Message   string         `json:"message"`
	Component string         `json:"component,omitempty"`
	TenantID  *int           `json:"tenant_id,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

// Logger handles PostgreSQL logging operations
type Logger struct {
	db *sql.DB
}

// NewLogger creates a new PostgreSQL logger
func NewLogger(db *conn.DB) *Logger {
	return &Logger{
		db: db.DB,
	}
}

// LogSystemEvent logs a system event to PostgreSQL
func (l *Logger) LogSystemEvent(ctx context.Context, logEntry SystemLog) error {

	// Insert into system_logs table
	query := `
		INSERT INTO system_logs (level, log, created_at)
		VALUES ($1, $2, CURRENT_TIMESTAMP)
		RETURNING id
	`

	// Prepare log JSON structure
	logData := map[string]any{
		"level":     logEntry.Level,
		"message":   logEntry.Message,
		"component": logEntry.Component,
		"data":      logEntry.Data,
	}

	if logEntry.TenantID != nil {
		logData["tenant_id"] = *logEntry.TenantID
	}

	logJSON, err := json.Marshal(logData)
	if err != nil {
		return fmt.Errorf("failed to marshal system log: %w", err)
	}

	var id int64
	err = l.db.QueryRowContext(ctx, query, logEntry.Level, string(logJSON)).Scan(&id)
	if err != nil {
		return fmt.Errorf("failed to insert system log: %w", err)
	}

	return nil
}

// SearchSystemLogs searches for system logs based on criteria
func (l *Logger) SearchSystemLogs(ctx context.Context, filters map[string]any) ([]SystemLog, error) {
	query := `
		SELECT id, level, log, created_at
		FROM system_logs
		WHERE 1=1
	`

	args := []any{}
	argIndex := 1

	// Add level filter if provided
	if level, ok := filters["level"].(string); ok {
		query += fmt.Sprintf(" AND level = $%d", argIndex)
		args = append(args, level)
		//nolint:gosec
		argIndex++
	}

	// Add date range filter if provided
	if startDate, ok := filters["start_date"].(time.Time); ok {
		query += fmt.Sprintf(" AND created_at >= $%d", argIndex)
		args = append(args, startDate)
		//nolint:gosec
		argIndex++
	}

	if endDate, ok := filters["end_date"].(time.Time); ok {
		query += fmt.Sprintf(" AND created_at <= $%d", argIndex)
		args = append(args, endDate)
		//nolint:gosec
		argIndex++
	}

	// Add component filter if provided
	if component, ok := filters["component"].(string); ok {
		query += fmt.Sprintf(" AND log::text LIKE $%d", argIndex)
		args = append(args, "%"+component+"%")
		//nolint:gosec
		argIndex++
	}

	query += " ORDER BY created_at DESC LIMIT 100"

	rows, err := l.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to search system logs: %w", err)
	}
	defer rows.Close()

	var logs []SystemLog
	for rows.Next() {
		var log SystemLog
		var logJSON string

		err := rows.Scan(
			&log.ID,
			&log.Level,
			&logJSON,
			&log.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan system log row: %w", err)
		}

		// Parse JSON log data
		var logData map[string]any
		if err := json.Unmarshal([]byte(logJSON), &logData); err != nil {
			log.Data = map[string]any{"raw": logJSON}
		} else {
			if message, ok := logData["message"].(string); ok {
				log.Message = message
			}
			if component, ok := logData["component"].(string); ok {
				log.Component = component
			}
			if data, ok := logData["data"].(map[string]any); ok {
				log.Data = data
			}
			if tenantIDFloat, ok := logData["tenant_id"].(float64); ok {
				tenantID := int(tenantIDFloat)
				log.TenantID = &tenantID
			}
		}

		logs = append(logs, log)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating system log rows: %w", err)
	}

	return logs, nil
}

// SanitizeForLog removes sensitive information from data before logging
func SanitizeForLog(data map[string]any) map[string]any {
	// Normalize through JSON before walking. sanitizeRecursive only descends into
	// map[string]any and []any, so a Go struct nested inside the map falls into its default
	// branch and is returned untouched. AddProviderRequestToClientRequest hits exactly that
	// case: StructToMap short-circuits when the top level is already a map, leaving values
	// like PaycellRequestHeader as structs, and their applicationPwd reached the log in
	// cleartext. LogRequest/LogResponse already round-trip, so for them this is a no-op.
	if normalized, err := normalizeForSanitize(data); err == nil {
		data = normalized
	}

	result := sanitizeRecursive(data)
	if sanitizedMap, ok := result.(map[string]any); ok {
		return sanitizedMap
	}
	return data // fallback to original data if type assertion fails
}

// normalizeForSanitize converts any nested structs into plain map[string]any so the
// recursive walk below can actually see their fields.
func normalizeForSanitize(data map[string]any) (map[string]any, error) {
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}

	var normalized map[string]any
	if err := json.Unmarshal(encoded, &normalized); err != nil {
		return nil, err
	}

	return normalized, nil
}

// sanitizeRecursive recursively sanitizes nested objects and arrays
func sanitizeRecursive(data any) any {
	switch v := data.(type) {
	case map[string]any:
		return sanitizeMap(v)
	case []any:
		return sanitizeSlice(v)
	case []map[string]any:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = sanitizeRecursive(item)
		}
		return result
	case string:
		return redactCardInputs(v)
	default:
		return v
	}
}

// cardInputNames are form fields that carry a PAN or CVV. Providers such as Nkolay answer a 3D
// request with an auto-submitting HTML form that echoes the card, and that HTML is logged as a
// plain string where the key-based masking above never looks. posnetData2 is Yapı Kredi's
// bank-encrypted card block in its 3D form.
const cardInputNames = `pan|cv2|cvv|cvc|cvv2|cvc2|cardcvv2|cardcvc2|cardnumber|card_number|cardno|creditcardno|posnetdata2`

// Quotes may arrive JSON-escaped (\") when the HTML sits inside a raw provider response body.
var (
	cardInputNameFirst  = regexp.MustCompile(`(?i)(<input\b[^>]*?\bname\s*=\s*\\?["']?(?:` + cardInputNames + `)\\?["']?[\s/][^>]*?\bvalue\s*=\s*)(\\?"[^"]*?\\?"|\\?'[^']*?\\?'|[^\s>]+)`)
	cardInputValueFirst = regexp.MustCompile(`(?i)(<input\b[^>]*?\bvalue\s*=\s*)(\\?"[^"]*?\\?"|\\?'[^']*?\\?'|[^\s>]+)([^>]*?\bname\s*=\s*\\?["']?(?:` + cardInputNames + `)\\?["']?[\s/>])`)
)

// redactCardInputs blanks the value of card-bearing <input> fields inside an HTML string. Only
// the logged copy is rewritten; the response returned to the client keeps the original form.
func redactCardInputs(s string) string {
	if !strings.Contains(s, "nput") && !strings.Contains(s, "NPUT") {
		return s
	}
	s = cardInputNameFirst.ReplaceAllString(s, `${1}"***"`)
	return cardInputValueFirst.ReplaceAllString(s, `${1}"***"${3}`)
}

// sanitizeMap sanitizes a map of string to any
func sanitizeMap(data map[string]any) map[string]any {
	sanitized := make(map[string]any)

	// Define sensitive field patterns. "cvv"/"cvc" and the credential patterns must stay in
	// this list: previously they were missing, so the isCVV branch below was unreachable and
	// CVV plus Paycell's applicationPwd were written to the provider tables in cleartext.
	// Storing CVV after authorization violates PCI-DSS 3.2, so it is dropped entirely.
	//
	// Do NOT add "token" here. cardToken is read back out of the log to complete 3D payments
	// (provider/paycell/paycell.go:275 and :396); masking it would break payment completion.
	// "sx" is Nkolay's merchant token (sx, sxList, sxCancel); nothing reads it back from the log.
	// identityNumber (TCKN), iban and taxNumber arrive with iyzico buyers and sub-merchants; nothing
	// reads them back from the log either.
	sensitiveFields := []string{
		"cardnumber", "card_number", "credit", "pan",
		"cvv", "cvc",
		"applicationpwd", "password", "passwd", "pwd", "secret", "securecode", "sx",
		"identitynumber", "iban", "taxnumber",
	}

	// Credentials are redacted whole. maskGenericSensitive keeps the first and last two
	// characters, which is fine for a PAN fragment but still leaks a short shared secret.
	credentialFields := []string{"applicationpwd", "password", "passwd", "pwd", "secret", "securecode", "sx"}

	for key, value := range data {
		keyLower := strings.ToLower(key)
		shouldSanitize := false
		isCardNumber := false
		isCVV := false
		isCredential := false

		// Check if field should be sanitized
		for _, sensitiveField := range sensitiveFields {
			if strings.Contains(keyLower, sensitiveField) {
				shouldSanitize = true
				if strings.Contains(keyLower, "cardnumber") || strings.Contains(keyLower, "card_number") {
					isCardNumber = true
				}
				if strings.Contains(keyLower, "cvv") || strings.Contains(keyLower, "cvc") {
					isCVV = true
				}
				break
			}
		}

		if shouldSanitize {
			for _, credentialField := range credentialFields {
				if strings.Contains(keyLower, credentialField) {
					isCredential = true
					break
				}
			}
		}

		if shouldSanitize {
			if strValue, ok := value.(string); ok {
				if isCredential {
					sanitized[key] = "***REDACTED***"
				} else if isCardNumber {
					sanitized[key] = maskCardNumber(strValue)
				} else if isCVV {
					sanitized[key] = "***"
				} else {
					sanitized[key] = maskGenericSensitive(strValue)
				}
			} else {
				sanitized[key] = "***REDACTED***"
			}
		} else {
			// Recursively sanitize nested objects
			sanitized[key] = sanitizeRecursive(value)
		}
	}

	return sanitized
}

// sanitizeSlice sanitizes a slice of any type
func sanitizeSlice(data []any) []any {
	sanitized := make([]any, len(data))
	for i, item := range data {
		sanitized[i] = sanitizeRecursive(item)
	}
	return sanitized
}

// maskCardNumber masks a card number showing only first 4 and last 4 digits
func maskCardNumber(cardNumber string) string {
	if len(cardNumber) <= 8 {
		return "****"
	}

	// Remove any spaces or dashes
	cleaned := strings.ReplaceAll(strings.ReplaceAll(cardNumber, " ", ""), "-", "")

	if len(cleaned) <= 8 {
		return "****"
	}

	return cleaned[:4] + "********" + cleaned[len(cleaned)-4:]
}

// maskGenericSensitive masks generic sensitive data
func maskGenericSensitive(value string) string {
	if len(value) <= 4 {
		return "***REDACTED***"
	}
	return value[:2] + "***" + value[len(value)-2:]
}

// GetAllTenants retrieves all tenants with id and username from the database
func (l *Logger) GetAllTenants(ctx context.Context) ([]map[string]any, error) {
	query := `SELECT id, username FROM tenants ORDER BY id`

	rows, err := l.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query tenants: %w", err)
	}
	defer rows.Close()

	var tenants []map[string]any
	for rows.Next() {
		var id int
		var username string

		if err := rows.Scan(&id, &username); err != nil {
			return nil, fmt.Errorf("failed to scan tenant row: %w", err)
		}

		tenants = append(tenants, map[string]any{
			"id":   id,
			"name": username,
		})
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating tenant rows: %w", err)
	}

	return tenants, nil
}

// GetActiveProviders retrieves providers that have tenant configurations
func (l *Logger) GetActiveProviders(ctx context.Context) ([]map[string]any, error) {
	query := `
		SELECT p.name, COUNT(DISTINCT tc.tenant_id) as tenant_count
		FROM providers p
		INNER JOIN tenant_configs tc ON p.id = tc.provider_id
		WHERE p.active = true
		GROUP BY p.id, p.name
		ORDER BY p.name`

	rows, err := l.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query active providers: %w", err)
	}
	defer rows.Close()

	var providers []map[string]any
	for rows.Next() {
		var name string
		var tenantCount int

		if err := rows.Scan(&name, &tenantCount); err != nil {
			return nil, fmt.Errorf("failed to scan provider row: %w", err)
		}

		providers = append(providers, map[string]any{
			"id":           name,
			"name":         cases.Title(language.English).String(name),
			"tenant_count": tenantCount,
		})
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating provider rows: %w", err)
	}

	return providers, nil
}
