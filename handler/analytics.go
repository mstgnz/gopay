package handler

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/mstgnz/gopay/infra/logger"
	"github.com/mstgnz/gopay/infra/middle"
	"github.com/mstgnz/gopay/infra/postgres"
	"github.com/mstgnz/gopay/infra/response"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// AnalyticsHandler handles analytics related HTTP requests
type AnalyticsHandler struct {
	logger *postgres.Logger
}

// getTenantContext extracts tenant information from request context
// Returns tenantID from JWT token and whether user is admin (tenant_id=1)
func (h *AnalyticsHandler) getTenantContext(r *http.Request) (tenantID string, isAdmin bool) {
	tenantID = middle.GetTenantIDFromContext(r.Context())
	isAdmin = isAdminTenant(tenantID)
	return
}

// NewAnalyticsHandler creates a new analytics handler
func NewAnalyticsHandler(logger *postgres.Logger) *AnalyticsHandler {
	return &AnalyticsHandler{
		logger: logger,
	}
}

// DashboardStats represents the main dashboard statistics
type DashboardStats struct {
	TotalPayments       int     `json:"totalPayments"`
	SuccessRate         float64 `json:"successRate"`
	TotalVolume         float64 `json:"totalVolume"`
	AvgResponseTime     float64 `json:"avgResponseTime"`
	TotalPaymentsChange string  `json:"totalPaymentsChange"`
	SuccessRateChange   string  `json:"successRateChange"`
	TotalVolumeChange   string  `json:"totalVolumeChange"`
	AvgResponseChange   string  `json:"avgResponseChange"`
	ActiveTenants       int     `json:"activeTenants"`
	ActiveProviders     int     `json:"activeProviders"`
	Environment         string  `json:"environment"`
}

// ProviderStats represents provider-specific statistics
type ProviderStats struct {
	Name         string  `json:"name"`
	Status       string  `json:"status"`
	ResponseTime string  `json:"responseTime"`
	Transactions int     `json:"transactions"`
	SuccessRate  float64 `json:"successRate"`
	Environment  string  `json:"environment"`
	TenantCount  int     `json:"tenantCount"`
}

// RecentActivity represents recent payment activity
type RecentActivity struct {
	Type     string `json:"type"`
	Provider string `json:"provider"`
	Amount   string `json:"amount"`
	Status   string `json:"status"`
	Time     string `json:"time"`
	ID       string `json:"id"`
	TenantID string `json:"tenantId"`
	Env      string `json:"environment"`
	Request  string `json:"request"`
	Response string `json:"response"`
	Endpoint string `json:"endpoint"`
}

// AnalyticsFilters represents the filters for analytics queries
type AnalyticsFilters struct {
	TenantID    *int    `json:"tenantId,omitempty"`
	ProviderID  *string `json:"providerId,omitempty"`
	Environment *string `json:"environment,omitempty"`
	Month       int     `json:"month"` // For trends chart
	Year        int     `json:"year"`  // For trends chart
}

// GetDashboardStats returns main dashboard statistics
func (h *AnalyticsHandler) GetDashboardStats(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Parse filters from query parameters
	filters := h.parseAnalyticsFilters(r)

	var stats DashboardStats
	var err error

	if h.logger != nil {
		stats, err = h.getRealDashboardStats(ctx, filters)
		if err != nil {
			logger.Warn("Failed to get real dashboard stats", logger.LogContext{
				TenantID: fmt.Sprintf("%v", filters.TenantID),
				Fields: map[string]any{
					"error":   err.Error(),
					"filters": filters,
				},
			})
			stats = DashboardStats{}
		}
	} else {
		stats = DashboardStats{}
	}

	response.Success(w, http.StatusOK, "Dashboard stats retrieved successfully", stats)
}

// noTenant matches no rows: the scope of a caller whose own tenant id cannot be read.
const noTenant = -1

// parseAnalyticsFilters parses query parameters into analytics filters with tenant security
func (h *AnalyticsHandler) parseAnalyticsFilters(r *http.Request) AnalyticsFilters {
	now := time.Now()
	filters := AnalyticsFilters{
		Month: int(now.Month()), // default to current month (1-12)
		Year:  now.Year(),       // default to current year
	}

	// Get tenant context from JWT
	userTenantID, isAdmin := h.getTenantContext(r)

	// Parse month
	if monthStr := r.URL.Query().Get("month"); monthStr != "" {
		if m, err := strconv.Atoi(monthStr); err == nil && m >= 1 && m <= 12 {
			filters.Month = m
		}
	}

	// Parse year
	if yearStr := r.URL.Query().Get("year"); yearStr != "" {
		if y, err := strconv.Atoi(yearStr); err == nil && y >= 2020 && y <= 2030 {
			filters.Year = y
		}
	}

	// A nil TenantID means every tenant, so only the admin may leave it nil. A non-admin is scoped to
	// its own tenant whatever tenant_id says; an unreadable own id scopes it to no tenant at all.
	if !isAdmin {
		ownTenant, err := strconv.Atoi(userTenantID)
		if err != nil {
			ownTenant = noTenant
		}
		filters.TenantID = &ownTenant
	} else if tenantStr := r.URL.Query().Get("tenant_id"); tenantStr != "" && tenantStr != "all" {
		if tenantID, err := strconv.Atoi(tenantStr); err == nil {
			filters.TenantID = &tenantID
		}
	}

	// Parse provider_id
	if providerStr := r.URL.Query().Get("provider_id"); providerStr != "" && providerStr != "all" {
		filters.ProviderID = &providerStr
	}

	// Parse environment
	if envStr := r.URL.Query().Get("environment"); envStr != "" && envStr != "all" {
		if envStr == "sandbox" || envStr == "production" {
			filters.Environment = &envStr
		}
	}

	return filters
}

// GetProviderStats returns provider-specific statistics
func (h *AnalyticsHandler) GetProviderStats(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Parse filters from query parameters
	filters := h.parseAnalyticsFilters(r)

	var providers []ProviderStats
	var err error

	if h.logger != nil {
		providers, err = h.getRealProviderStats(ctx, filters)
		if err != nil {
			logger.Warn("Failed to get real provider stats", logger.LogContext{
				TenantID: fmt.Sprintf("%v", filters.TenantID),
				Fields: map[string]any{
					"error":   err.Error(),
					"filters": filters,
				},
			})
			providers = []ProviderStats{}
		}
	} else {
		providers = []ProviderStats{}
	}

	response.Success(w, http.StatusOK, "Provider stats retrieved successfully", providers)
}

// GetRecentActivity returns recent payment activity
func (h *AnalyticsHandler) GetRecentActivity(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Parse limit parameter (default 10)
	limitStr := r.URL.Query().Get("limit")
	limit := 10
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 50 {
			limit = l
		}
	}

	// Parse filters from query parameters
	filters := h.parseAnalyticsFilters(r)

	var activities []RecentActivity
	var err error

	if h.logger != nil {
		activities, err = h.getRealRecentActivity(ctx, filters, limit)
		if err != nil {
			logger.Warn("Failed to get real recent activity", logger.LogContext{
				TenantID: fmt.Sprintf("%v", filters.TenantID),
				Fields: map[string]any{
					"error":   err.Error(),
					"limit":   limit,
					"filters": filters,
				},
			})
			activities = []RecentActivity{}
		}
	} else {
		activities = []RecentActivity{}
	}

	response.Success(w, http.StatusOK, "Recent activity retrieved successfully", activities)
}

// GetActiveProviders returns list of available providers
func (h *AnalyticsHandler) GetActiveProviders(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var providers []map[string]any = []map[string]any{}
	var err error

	if h.logger != nil {
		providers, err = h.getRealActiveProviders(ctx)
		if err != nil {
			logger.Warn("Failed to get active providers", logger.LogContext{
				Fields: map[string]any{
					"error": err.Error(),
				},
			})
		}
	}

	response.Success(w, http.StatusOK, "Active providers retrieved successfully", providers)
}

// GetActiveTenants returns list of active tenants
func (h *AnalyticsHandler) GetActiveTenants(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var tenants []map[string]any
	var err error

	if h.logger != nil {
		tenants, err = h.getRealActiveTenants(ctx)
		if err != nil {
			logger.Warn("Failed to get active tenants", logger.LogContext{
				Fields: map[string]any{
					"error": err.Error(),
				},
			})
			tenants = []map[string]any{}
		}
	} else {
		tenants = []map[string]any{}
	}

	callerTenantID, isAdmin := h.getTenantContext(r)
	response.Success(w, http.StatusOK, "Active tenants retrieved successfully", visibleTenants(tenants, callerTenantID, isAdmin))
}

// visibleTenants limits a non-admin caller to its own tenant row. The full list holds every
// merchant's login username, which with an unthrottled login was a ready target list.
func visibleTenants(tenants []map[string]any, callerTenantID string, isAdmin bool) []map[string]any {
	if isAdmin {
		return tenants
	}
	own := []map[string]any{}
	for _, tenant := range tenants {
		if fmt.Sprintf("%v", tenant["id"]) == callerTenantID {
			own = append(own, tenant)
		}
	}
	return own
}

// getRealActiveProviders fetches active providers from PostgreSQL
func (h *AnalyticsHandler) getRealActiveProviders(ctx context.Context) ([]map[string]any, error) {
	return h.logger.GetActiveProviders(ctx)
}

// getRealActiveTenants fetches all tenants from PostgreSQL
func (h *AnalyticsHandler) getRealActiveTenants(ctx context.Context) ([]map[string]any, error) {
	return h.logger.GetAllTenants(ctx)
}

// SearchPaymentByID searches for a specific payment by ID with tenant security
func (h *AnalyticsHandler) SearchPaymentByID(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Get tenant context from JWT
	userTenantID, isAdmin := h.getTenantContext(r)

	// Parse required parameters
	tenantIDStr := r.URL.Query().Get("tenant_id")
	providerID := r.URL.Query().Get("provider_id")
	paymentID := r.URL.Query().Get("payment_id")

	// Validate required parameters
	if tenantIDStr == "" || tenantIDStr == "all" {
		response.Error(w, http.StatusBadRequest, "tenant_id is required", fmt.Errorf("tenant_id parameter is missing or set to 'all'"))
		return
	}

	if providerID == "" || providerID == "all" {
		response.Error(w, http.StatusBadRequest, "provider_id is required", fmt.Errorf("provider_id parameter is missing or set to 'all'"))
		return
	}

	if paymentID == "" {
		response.Error(w, http.StatusBadRequest, "payment_id is required", fmt.Errorf("payment_id parameter is missing"))
		return
	}

	// Apply tenant security rules
	// Rule: Admin users (tenant_id=1) can search any tenant's data
	// Rule: Non-admin users can only search their own data (tenant_id parameter must match their tenant_id)
	var finalTenantID int
	if requestedTenantID, err := strconv.Atoi(tenantIDStr); err != nil {
		response.Error(w, http.StatusBadRequest, "invalid tenant_id", err)
		return
	} else {
		if isAdmin {
			// Admin users (tenant_id=1) can search any tenant's data
			finalTenantID = requestedTenantID
		} else {
			// Non-admin users: tenant_id parameter must match their own tenant_id
			if userTenantIDInt, err := strconv.Atoi(userTenantID); err != nil {
				response.Error(w, http.StatusInternalServerError, "invalid user tenant in session", err)
				return
			} else {
				if requestedTenantID != userTenantIDInt {
					response.Error(w, http.StatusForbidden, "access denied", fmt.Errorf("cannot access tenant %d data", requestedTenantID))
					return
				}
				finalTenantID = userTenantIDInt
			}
		}
	}

	var activities []RecentActivity

	if h.logger != nil {
		found, searchErr := h.logger.PaymentActivity(ctx, finalTenantID, providerID, paymentID)
		activities = toRecentActivity(found)
		if searchErr != nil {
			logger.Warn("Failed to search payment", logger.LogContext{
				TenantID: fmt.Sprintf("%d", finalTenantID),
				Fields: map[string]any{
					"error":       searchErr.Error(),
					"tenant_id":   finalTenantID,
					"provider":    providerID,
					"payment_id":  paymentID,
					"user_tenant": userTenantID,
					"is_admin":    isAdmin,
				},
			})
		}
	}

	if len(activities) == 0 {
		response.Error(w, http.StatusNotFound, "Payment not found", fmt.Errorf("no payment found with ID %s for tenant %d and provider %s", paymentID, finalTenantID, providerID))
		return
	}

	// Return all matching payments
	response.Success(w, http.StatusOK, "Payment found successfully", activities)
}

// dashboardHours is the period the dashboard and the provider cards cover; each is compared with the
// same period before it.
const dashboardHours = 24

func (f AnalyticsFilters) paymentFilter() postgres.PaymentFilter {
	filter := postgres.PaymentFilter{TenantID: f.TenantID}
	if f.ProviderID != nil {
		filter.Provider = *f.ProviderID
	}
	if f.Environment != nil {
		filter.Environment = *f.Environment
	}
	return filter
}

func (f AnalyticsFilters) environmentLabel() string {
	if f.Environment == nil {
		return "all"
	}
	return *f.Environment
}

// periodTotals sums the providers of one dashboard period.
type periodTotals struct {
	total, successful, providers int
	volume, avgMs                float64
}

func (t periodTotals) successRate() float64 { return percent(t.successful, t.total) }

func (h *AnalyticsHandler) periodTotals(ctx context.Context, filter postgres.PaymentFilter, hoursAgo int) (periodTotals, error) {
	var sum periodTotals
	payments, err := h.logger.PaymentTotalsByProvider(ctx, filter, dashboardHours, hoursAgo)
	if err != nil {
		return sum, err
	}
	for _, p := range payments {
		sum.total += p.Total
		sum.successful += p.Successful
		sum.volume += p.Volume
		sum.providers++
	}
	times, err := h.logger.ResponseTimes(ctx, filter, dashboardHours, hoursAgo)
	if err != nil {
		return sum, err
	}
	requests := 0
	for _, t := range times {
		requests += t.Requests
		sum.avgMs += t.AvgMs * float64(t.Requests)
	}
	if requests > 0 {
		sum.avgMs /= float64(requests)
	}
	return sum, nil
}

// getRealDashboardStats counts the payments of the last day and compares them with the day before.
func (h *AnalyticsHandler) getRealDashboardStats(ctx context.Context, filters AnalyticsFilters) (DashboardStats, error) {
	filter := filters.paymentFilter()
	current, err := h.periodTotals(ctx, filter, 0)
	if err != nil {
		return DashboardStats{}, err
	}
	previous, err := h.periodTotals(ctx, filter, dashboardHours)
	if err != nil {
		return DashboardStats{}, err
	}
	tenants, err := h.logger.ActiveTenants(ctx, filter, dashboardHours)
	if err != nil {
		return DashboardStats{}, err
	}

	return DashboardStats{
		TotalPayments:       current.total,
		SuccessRate:         round2(current.successRate()),
		TotalVolume:         round2(current.volume),
		AvgResponseTime:     round2(current.avgMs),
		TotalPaymentsChange: percentChange(float64(current.total), float64(previous.total)),
		SuccessRateChange:   successRateChange(current, previous),
		TotalVolumeChange:   percentChange(current.volume, previous.volume),
		AvgResponseChange:   responseTimeChange(current, previous),
		ActiveTenants:       tenants,
		ActiveProviders:     current.providers,
		Environment:         filters.environmentLabel(),
	}, nil
}

// getRealProviderStats reports the last day of every provider a tenant has configured.
func (h *AnalyticsHandler) getRealProviderStats(ctx context.Context, filters AnalyticsFilters) ([]ProviderStats, error) {
	configured, err := h.logger.GetActiveProviders(ctx)
	if err != nil {
		return nil, err
	}
	payments, err := h.logger.PaymentTotalsByProvider(ctx, filters.paymentFilter(), dashboardHours, 0)
	if err != nil {
		return nil, err
	}
	times, err := h.logger.ResponseTimes(ctx, filters.paymentFilter(), dashboardHours, 0)
	if err != nil {
		return nil, err
	}

	stats := []ProviderStats{}
	for _, provider := range configured {
		key := provider["id"].(string)
		if filters.ProviderID != nil && *filters.ProviderID != key {
			continue
		}
		totals, took := payments[key], times[key].AvgMs
		status := "offline"
		switch {
		case took > slowProviderMs:
			status = "degraded"
		case totals.Total > 0:
			status = "online"
		}
		stats = append(stats, ProviderStats{
			Name:         provider["name"].(string),
			Status:       status,
			ResponseTime: fmt.Sprintf("%.0fms", took),
			Transactions: totals.Total,
			SuccessRate:  round2(percent(totals.Successful, totals.Total)),
			Environment:  filters.environmentLabel(),
			TenantCount:  provider["tenant_count"].(int),
		})
	}
	return stats, nil
}

// slowProviderMs is the average response time above which a provider is shown as degraded.
const slowProviderMs = 400

// getRealRecentActivity reads the newest logged requests in the caller's scope.
func (h *AnalyticsHandler) getRealRecentActivity(ctx context.Context, filters AnalyticsFilters, limit int) ([]RecentActivity, error) {
	found, err := h.logger.RecentActivity(ctx, filters.paymentFilter(), limit)
	if err != nil {
		return nil, err
	}
	return toRecentActivity(found), nil
}

func toRecentActivity(found []postgres.Activity) []RecentActivity {
	out := make([]RecentActivity, 0, len(found))
	for _, a := range found {
		kind := "payment"
		if a.Refund {
			kind = "refund"
		}
		age := fmt.Sprintf("%.0fm ago", a.Age.Minutes())
		if a.Age >= time.Hour {
			age = fmt.Sprintf("%.0fh ago", a.Age.Hours())
		}
		out = append(out, RecentActivity{
			Type:     kind,
			Provider: cases.Title(language.English).String(a.Provider),
			Amount:   fmt.Sprintf("₺%.2f", a.Amount),
			Status:   a.Outcome,
			Time:     age,
			ID:       a.PaymentID,
			TenantID: strconv.Itoa(a.TenantID),
			Env:      a.Environment,
			Request:  a.Request,
			Response: a.Response,
			Endpoint: a.Endpoint,
		})
	}
	return out
}

// GetPaymentTrends returns a month's payments per day for the chart
func (h *AnalyticsHandler) GetPaymentTrends(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	filters := h.parseAnalyticsFilters(r)
	var days map[int]postgres.DayTotals
	if h.logger != nil {
		var err error
		if days, err = h.logger.DailyPayments(ctx, filters.paymentFilter(), filters.Year, time.Month(filters.Month)); err != nil {
			logger.Warn("Failed to get real payment trends", logger.LogContext{
				TenantID: fmt.Sprintf("%v", filters.TenantID),
				Fields: map[string]any{
					"error":   err.Error(),
					"filters": filters,
				},
			})
		}
	}
	response.Success(w, http.StatusOK, "Payment trends retrieved successfully", monthChart(filters.Year, time.Month(filters.Month), days))
}

// monthChart lays the days out for Chart.js; a day without payments is a zero.
func monthChart(year int, month time.Month, days map[int]postgres.DayTotals) map[string]any {
	first := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	n := first.AddDate(0, 1, -1).Day()
	labels, volume := make([]string, n), make([]float64, n)
	successful, failed := make([]int, n), make([]int, n)
	for i := range n {
		d := days[i+1]
		labels[i] = first.AddDate(0, 0, i).Format("Jan 2")
		successful[i], failed[i], volume[i] = d.Successful, d.Failed, d.Volume
	}
	dataset := func(label string, data []int, border, background string) map[string]any {
		return map[string]any{"label": label, "data": data, "borderColor": border, "backgroundColor": background}
	}
	return map[string]any{
		"labels": labels,
		"datasets": []map[string]any{
			dataset("Successful Payments", successful, "#10B981", "rgba(16, 185, 129, 0.1)"),
			dataset("Failed Payments", failed, "#EF4444", "rgba(239, 68, 68, 0.1)"),
		},
		"volume": volume,
	}
}

func percent(part, whole int) float64 {
	if whole == 0 {
		return 0
	}
	return float64(part) / float64(whole) * 100
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// percentChange words how a value moved against the previous period.
func percentChange(current, previous float64) string {
	if previous == 0 {
		if current > 0 {
			return fmt.Sprintf("+∞%% from previous %dh", dashboardHours)
		}
		return "No previous data"
	}
	return changeText((current-previous)/previous*100, "%+.1f%%")
}

// successRateChange is in percentage points.
func successRateChange(current, previous periodTotals) string {
	switch {
	case previous.total > 0:
		return changeText(current.successRate()-previous.successRate(), "%+.1f%%")
	case current.total > 0:
		return fmt.Sprintf("+%.1f%% (no previous data)", current.successRate())
	default:
		return "No data available"
	}
}

func responseTimeChange(current, previous periodTotals) string {
	switch {
	case previous.avgMs > 0:
		return changeText(current.avgMs-previous.avgMs, "%+.0fms")
	case current.avgMs > 0:
		return fmt.Sprintf("%.0fms (no previous data)", current.avgMs)
	default:
		return "No data available"
	}
}

func changeText(change float64, format string) string {
	if change == 0 {
		return fmt.Sprintf("No change from previous %dh", dashboardHours)
	}
	return fmt.Sprintf(format+" from previous %dh", change, dashboardHours)
}
