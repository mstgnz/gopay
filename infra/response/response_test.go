package response

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSuccessResponse(t *testing.T) {
	w := httptest.NewRecorder()

	Success(w, http.StatusOK, "Test successful", map[string]string{"key": "value"})

	if w.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", w.Code)
	}

	contentType := w.Header().Get("Content-Type")
	if contentType != "application/json" {
		t.Errorf("Expected Content-Type 'application/json', got '%s'", contentType)
	}
}

func TestErrorResponse(t *testing.T) {
	w := httptest.NewRecorder()

	Error(w, http.StatusBadRequest, "Test error", nil)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected status 400, got %d", w.Code)
	}

	contentType := w.Header().Get("Content-Type")
	if contentType != "application/json" {
		t.Errorf("Expected Content-Type 'application/json', got '%s'", contentType)
	}
}

// Error bodies stay byte-equal for every consumer; only ErrorWithCode with a code adds errorCode.
func TestErrorCodeOnlyWhenGiven(t *testing.T) {
	cases := []struct {
		name  string
		write func(w http.ResponseWriter)
		want  string
	}{
		{"Error", func(w http.ResponseWriter) {
			Error(w, http.StatusInternalServerError, "Payment failed", errors.New("x"))
		}, `{"code":500,"success":false,"message":"Payment failed","error":"x"}`},
		{"ErrorWithCode without a code", func(w http.ResponseWriter) {
			ErrorWithCode(w, http.StatusInternalServerError, "Payment failed", "", errors.New("x"))
		}, `{"code":500,"success":false,"message":"Payment failed","error":"x"}`},
		{"ErrorWithCode", func(w http.ResponseWriter) {
			ErrorWithCode(w, http.StatusInternalServerError, "Payment failed", "PROVIDER_UNREACHABLE", errors.New("x"))
		}, `{"code":500,"success":false,"message":"Payment failed","error":"x","errorCode":"PROVIDER_UNREACHABLE"}`},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		c.write(w)
		if got := w.Body.String(); got != c.want {
			t.Errorf("%s: body = %s, want %s", c.name, got, c.want)
		}
	}
}

func BenchmarkSuccessResponse(b *testing.B) {
	data := map[string]string{"test": "data"}

	for b.Loop() {
		w := httptest.NewRecorder()
		Success(w, http.StatusOK, "Benchmark test", data)
	}
}
