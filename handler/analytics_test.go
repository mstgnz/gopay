package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mstgnz/gopay/infra/postgres"
)

func TestNewAnalyticsHandler(t *testing.T) {
	// Test with nil logger
	handler := NewAnalyticsHandler(nil)
	if handler == nil {
		t.Fatal("NewAnalyticsHandler should not return nil")
	}

	if handler.logger != nil {
		t.Error("Handler should store nil logger")
	}

	// Test with mock logger (using postgres.Logger)
	logger := &postgres.Logger{}
	handler2 := NewAnalyticsHandler(logger)

	if handler2 == nil {
		t.Fatal("NewAnalyticsHandler should not return nil")
	}

	if handler2.logger != logger {
		t.Error("Handler should store the logger")
	}
}

func TestAnalyticsHandler_GetDashboardStats(t *testing.T) {
	tests := []struct {
		name           string
		tenantID       string
		hoursParam     string
		expectedStatus int
		logger         *postgres.Logger
	}{
		{
			name:           "successful stats with nil logger (fallback to demo data)",
			hoursParam:     "24",
			expectedStatus: 200,
			logger:         nil,
		},
		{
			name:           "successful stats with tenant and nil logger",
			tenantID:       "APP1",
			hoursParam:     "48",
			expectedStatus: 200,
			logger:         nil,
		},
		{
			name:           "invalid hours parameter - fallback to 24",
			hoursParam:     "abc",
			expectedStatus: 200,
			logger:         nil,
		},
		{
			name:           "hours over limit - fallback to 24",
			hoursParam:     "200",
			expectedStatus: 200,
			logger:         nil,
		},
		{
			name:           "negative hours - fallback to 24",
			hoursParam:     "-5",
			expectedStatus: 200,
			logger:         nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := NewAnalyticsHandler(tt.logger)

			url := "/analytics/dashboard"
			if tt.hoursParam != "" {
				url += "?hours=" + tt.hoursParam
			}

			req := httptest.NewRequest("GET", url, nil)
			if tt.tenantID != "" {
				req.Header.Set("X-Tenant-ID", tt.tenantID)
			}

			w := httptest.NewRecorder()
			handler.GetDashboardStats(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("Expected status %d, got %d", tt.expectedStatus, w.Code)
			}

			// Verify response structure
			var response map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Errorf("Failed to unmarshal response: %v", err)
			}

			// Check if response has success field
			if success, ok := response["success"].(bool); !ok || !success {
				t.Error("Response should have success=true")
			}

			// Check if response has data field with expected structure
			if data, ok := response["data"].(map[string]any); ok {
				// Verify all required fields are present
				requiredFields := []string{"totalPayments", "successRate", "totalVolume", "avgResponseTime",
					"totalPaymentsChange", "successRateChange", "totalVolumeChange", "avgResponseChange"}

				for _, field := range requiredFields {
					if _, exists := data[field]; !exists {
						t.Errorf("Response should contain %s field", field)
					}
				}
			} else {
				t.Error("Response should contain data field with proper structure")
			}
		})
	}
}

func TestAnalyticsHandler_GetProviderStats(t *testing.T) {
	tests := []struct {
		name           string
		tenantID       string
		expectedStatus int
		logger         *postgres.Logger
	}{
		{
			name:           "successful provider stats with nil logger",
			tenantID:       "APP1",
			expectedStatus: 200,
			logger:         nil,
		},
		{
			name:           "successful provider stats without tenant",
			expectedStatus: 200,
			logger:         nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := NewAnalyticsHandler(tt.logger)

			req := httptest.NewRequest("GET", "/analytics/providers", nil)
			if tt.tenantID != "" {
				req.Header.Set("X-Tenant-ID", tt.tenantID)
			}

			w := httptest.NewRecorder()
			handler.GetProviderStats(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("Expected status %d, got %d", tt.expectedStatus, w.Code)
			}

			var response map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Errorf("Failed to unmarshal response: %v", err)
			}

			// Without a logger there is no data source, so the list is empty rather than invented.
			if data, ok := response["data"].([]any); ok {
				// Check first provider structure
				if len(data) > 0 {
					if provider, ok := data[0].(map[string]any); ok {
						requiredFields := []string{"name", "status", "responseTime", "transactions", "successRate"}
						for _, field := range requiredFields {
							if _, exists := provider[field]; !exists {
								t.Errorf("Provider stats should contain %s field", field)
							}
						}
					}
				}
			} else {
				t.Error("Response should contain data field with array")
			}
		})
	}
}

func TestAnalyticsHandler_GetRecentActivity(t *testing.T) {
	tests := []struct {
		name           string
		tenantID       string
		limitParam     string
		expectedStatus int
		logger         *postgres.Logger
	}{
		{
			name:           "successful recent activity",
			tenantID:       "APP1",
			limitParam:     "10",
			expectedStatus: 200,
			logger:         nil,
		},
		{
			name:           "successful recent activity without tenant",
			limitParam:     "5",
			expectedStatus: 200,
			logger:         nil,
		},
		{
			name:           "invalid limit parameter - fallback to 10",
			limitParam:     "abc",
			expectedStatus: 200,
			logger:         nil,
		},
		{
			name:           "limit over maximum - fallback to 50",
			limitParam:     "100",
			expectedStatus: 200,
			logger:         nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := NewAnalyticsHandler(tt.logger)

			url := "/analytics/recent"
			if tt.limitParam != "" {
				url += "?limit=" + tt.limitParam
			}

			req := httptest.NewRequest("GET", url, nil)
			if tt.tenantID != "" {
				req.Header.Set("X-Tenant-ID", tt.tenantID)
			}

			w := httptest.NewRecorder()
			handler.GetRecentActivity(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("Expected status %d, got %d", tt.expectedStatus, w.Code)
			}

			var response map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Errorf("Failed to unmarshal response: %v", err)
			}

			// Without a logger there is no data source, so the list is empty rather than invented.
			if data, ok := response["data"].([]any); ok {
				// Check first activity structure
				if len(data) > 0 {
					if activity, ok := data[0].(map[string]any); ok {
						requiredFields := []string{"type", "provider", "amount", "status", "time", "id"}
						for _, field := range requiredFields {
							if _, exists := activity[field]; !exists {
								t.Errorf("Recent activity should contain %s field", field)
							}
						}
					}
				}
			} else {
				t.Error("Response should contain data field with array")
			}
		})
	}
}

func TestAnalyticsHandler_GetPaymentTrends(t *testing.T) {
	tests := []struct {
		name           string
		tenantID       string
		hoursParam     string
		expectedStatus int
		logger         *postgres.Logger
	}{
		{
			name:           "successful payment trends",
			tenantID:       "APP1",
			hoursParam:     "24",
			expectedStatus: 200,
			logger:         nil,
		},
		{
			name:           "successful payment trends without tenant",
			hoursParam:     "48",
			expectedStatus: 200,
			logger:         nil,
		},
		{
			name:           "invalid hours parameter",
			hoursParam:     "abc",
			expectedStatus: 200,
			logger:         nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := NewAnalyticsHandler(tt.logger)

			url := "/analytics/trends"
			if tt.hoursParam != "" {
				url += "?hours=" + tt.hoursParam
			}

			req := httptest.NewRequest("GET", url, nil)
			if tt.tenantID != "" {
				req.Header.Set("X-Tenant-ID", tt.tenantID)
			}

			w := httptest.NewRecorder()
			handler.GetPaymentTrends(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("Expected status %d, got %d", tt.expectedStatus, w.Code)
			}

			var response map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Errorf("Failed to unmarshal response: %v", err)
			}

			// Check if response has trends data
			if data, ok := response["data"].(map[string]any); ok {
				if len(data) == 0 {
					t.Error("Response should contain trends data")
				}
			} else {
				t.Error("Response should contain data field")
			}
		})
	}
}

func TestAnalyticsHandler_HTTPMethods(t *testing.T) {
	handler := NewAnalyticsHandler(nil)

	tests := []struct {
		name    string
		method  string
		path    string
		handler func(w http.ResponseWriter, r *http.Request)
	}{
		{"dashboard stats", "GET", "/analytics/dashboard", handler.GetDashboardStats},
		{"provider stats", "GET", "/analytics/providers", handler.GetProviderStats},
		{"recent activity", "GET", "/analytics/recent", handler.GetRecentActivity},
		{"payment trends", "GET", "/analytics/trends", handler.GetPaymentTrends},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Test GET method (should work)
			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()
			tt.handler(w, req)

			if w.Code != 200 {
				t.Errorf("Expected status 200 for GET, got %d", w.Code)
			}

			// Test POST method (should still work but might return different response)
			req = httptest.NewRequest("POST", tt.path, nil)
			w = httptest.NewRecorder()
			tt.handler(w, req)

			// Analytics endpoints typically accept any method and process the request
			if w.Code >= 500 {
				t.Errorf("POST method should not cause server error, got %d", w.Code)
			}
		})
	}
}

func BenchmarkAnalyticsHandler_GetDashboardStats(b *testing.B) {
	handler := NewAnalyticsHandler(nil)
	req := httptest.NewRequest("GET", "/analytics/dashboard", nil)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		handler.GetDashboardStats(w, req)
	}
}

func BenchmarkAnalyticsHandler_GetProviderStats(b *testing.B) {
	handler := NewAnalyticsHandler(nil)
	req := httptest.NewRequest("GET", "/analytics/providers", nil)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		handler.GetProviderStats(w, req)
	}
}

func BenchmarkAnalyticsHandler_GetRecentActivity(b *testing.B) {
	handler := NewAnalyticsHandler(nil)
	req := httptest.NewRequest("GET", "/analytics/recent", nil)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		handler.GetRecentActivity(w, req)
	}
}

// Test edge cases and error handling for better coverage
func TestAnalyticsHandler_EdgeCases(t *testing.T) {
	handler := NewAnalyticsHandler(nil)

	// Test with extreme parameter values
	t.Run("dashboard stats with zero hours", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/analytics/dashboard?hours=0", nil)
		w := httptest.NewRecorder()
		handler.GetDashboardStats(w, req)

		if w.Code != 200 {
			t.Errorf("Expected status 200, got %d", w.Code)
		}
	})

	t.Run("recent activity with zero limit", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/analytics/activity?limit=0", nil)
		w := httptest.NewRecorder()
		handler.GetRecentActivity(w, req)

		if w.Code != 200 {
			t.Errorf("Expected status 200, got %d", w.Code)
		}
	})

	t.Run("payment trends with very large hours", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/analytics/trends?hours=999999", nil)
		w := httptest.NewRecorder()
		handler.GetPaymentTrends(w, req)

		if w.Code != 200 {
			t.Errorf("Expected status 200, got %d", w.Code)
		}
	})
}

// Test real analytics functions
func TestAnalyticsHandler_RealDataFunctions(t *testing.T) {
	// Test getRealDashboardStats
	t.Run("getRealDashboardStats with mock data", func(t *testing.T) {
		// Create a real handler but we'll need to mock the logger methods
		handler := NewAnalyticsHandler(nil)

		// We'll test the logic by calling the function directly with our mock
		// Since we can't easily mock the private methods, let's test the public methods instead

		// Test that the handler can handle nil logger gracefully
		req := httptest.NewRequest("GET", "/analytics/dashboard", nil)
		w := httptest.NewRecorder()
		handler.GetDashboardStats(w, req)

		if w.Code != 200 {
			t.Errorf("Expected status 200, got %d", w.Code)
		}
	})

	// Test getProviderVolume logic by testing the overall flow
	t.Run("provider volume calculation logic", func(t *testing.T) {
		handler := NewAnalyticsHandler(nil)

		// Test with nil logger - should return generated data
		req := httptest.NewRequest("GET", "/analytics/providers", nil)
		w := httptest.NewRecorder()
		handler.GetProviderStats(w, req)

		if w.Code != 200 {
			t.Errorf("Expected status 200, got %d", w.Code)
		}

		var response map[string]any
		_ = json.NewDecoder(w.Body).Decode(&response)

		if data, ok := response["data"]; ok {
			if providers, ok := data.([]any); ok && len(providers) > 0 {
				t.Logf("Generated %d provider stats", len(providers))
			}
		}
	})

	// Test getRealRecentActivity logic
	t.Run("recent activity with various conditions", func(t *testing.T) {
		handler := NewAnalyticsHandler(nil)

		// Test with different limit values
		testCases := []struct {
			limit string
			name  string
		}{
			{"5", "small limit"},
			{"25", "medium limit"},
			{"100", "large limit"},
			{"invalid", "invalid limit"},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest("GET", "/analytics/activity?limit="+tc.limit, nil)
				w := httptest.NewRecorder()
				handler.GetRecentActivity(w, req)

				if w.Code != 200 {
					t.Errorf("Expected status 200, got %d", w.Code)
				}
			})
		}
	})

	// Test getRealPaymentTrends
	t.Run("payment trends with various hours", func(t *testing.T) {
		handler := NewAnalyticsHandler(nil)

		testCases := []struct {
			hours string
			name  string
		}{
			{"24", "24 hours"},
			{"48", "48 hours"},
			{"168", "1 week"},
			{"200", "over limit"},
			{"invalid", "invalid hours"},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest("GET", "/analytics/trends?hours="+tc.hours, nil)
				w := httptest.NewRecorder()
				handler.GetPaymentTrends(w, req)

				if w.Code != 200 {
					t.Errorf("Expected status 200, got %d", w.Code)
				}

				var response map[string]any
				_ = json.NewDecoder(w.Body).Decode(&response)

				if data, ok := response["data"]; ok {
					if trends, ok := data.(map[string]any); ok {
						if _, hasLabels := trends["labels"]; !hasLabels {
							t.Error("Expected labels in trends data")
						}
						if _, hasDatasets := trends["datasets"]; !hasDatasets {
							t.Error("Expected datasets in trends data")
						}
					}
				}
			})
		}
	})
}

func TestChangeText(t *testing.T) {
	for _, tc := range []struct {
		current, previous float64
		want              string
	}{
		{0, 0, "No previous data"},
		{5, 0, "+∞% from previous 24h"},
		{15, 10, "+50.0% from previous 24h"},
		{5, 10, "-50.0% from previous 24h"},
		{10, 10, "No change from previous 24h"},
	} {
		if got := percentChange(tc.current, tc.previous); got != tc.want {
			t.Errorf("percentChange(%v, %v) = %q, want %q", tc.current, tc.previous, got, tc.want)
		}
	}

	day := func(total, successful int, ms float64) periodTotals {
		return periodTotals{total: total, successful: successful, avgMs: ms}
	}
	for _, tc := range []struct {
		current, previous periodTotals
		rate, ms          string
	}{
		{day(0, 0, 0), day(0, 0, 0), "No data available", "No data available"},
		{day(4, 3, 120), day(0, 0, 0), "+75.0% (no previous data)", "120ms (no previous data)"},
		{day(4, 3, 120), day(4, 2, 100), "+25.0% from previous 24h", "+20ms from previous 24h"},
		{day(4, 1, 80), day(4, 2, 100), "-25.0% from previous 24h", "-20ms from previous 24h"},
		{day(4, 2, 100), day(8, 4, 100), "No change from previous 24h", "No change from previous 24h"},
	} {
		if got := successRateChange(tc.current, tc.previous); got != tc.rate {
			t.Errorf("success rate change %q, want %q", got, tc.rate)
		}
		if got := responseTimeChange(tc.current, tc.previous); got != tc.ms {
			t.Errorf("response time change %q, want %q", got, tc.ms)
		}
	}
}
