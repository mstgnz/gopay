package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mstgnz/gopay/infra/config"
)

// requireTestDB skips unless a throwaway test database is configured. config.App() log.Fatal's
// without Postgres, and these tests write rows, so a database not named *_test is refused.
func requireTestDB(t *testing.T) {
	t.Helper()
	if os.Getenv("DB_HOST") == "" || !strings.HasSuffix(os.Getenv("DB_NAME"), "_test") {
		t.Skip("needs DB_HOST and a DB_NAME ending in _test")
	}
}

func insertPaycellLogRow(t *testing.T, paymentID, requestJSON string) {
	t.Helper()
	insertPaycellLogRowAt(t, "/test", paymentID, requestJSON)
}

func insertPaycellLogRowAt(t *testing.T, endpoint, paymentID, requestJSON string) {
	t.Helper()
	var id int64
	err := config.App().DB.QueryRow(
		`INSERT INTO paycell (tenant_id, request, payment_id, endpoint) VALUES (1, $1::jsonb, $2, $3) RETURNING id`,
		requestJSON, paymentID, endpoint,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert log row: %v", err)
	}
	t.Cleanup(func() {
		if _, err := config.App().DB.Exec(`DELETE FROM paycell WHERE id = $1`, id); err != nil {
			t.Errorf("delete log row %d: %v", id, err)
		}
	})
}

func TestGetPaymentRequestObjectFromLog(t *testing.T) {
	requireTestDB(t)
	paymentID := fmt.Sprintf("logobj-%d", time.Now().UnixNano())

	insertPaycellLogRow(t, paymentID, `{"result":{"code":"10009","message":"older"}}`)
	insertPaycellLogRow(t, paymentID, `{"result":{"code":"0","message":"newer"}}`)
	insertPaycellLogRow(t, paymentID, `{"other":{"code":"x"}}`)
	// A JSON null is not a value; it must not shadow the older object.
	insertPaycellLogRow(t, paymentID, `{"result":null}`)
	// A string is a payer's form field on a callback row logged before CallbackFormKey, even when its
	// text parses as JSON.
	insertPaycellLogRowAt(t, Complete3DEndpoint, "", fmt.Sprintf(`{"paymentId":%q,"result":"{\"code\":\"1\"}"}`, paymentID))

	got, err := GetPaymentRequestObjectFromLog("paycell", paymentID, "result")
	if err != nil {
		t.Fatalf("GetPaymentRequestObjectFromLog: %v", err)
	}
	// The newest row holding the object wins, and the object comes back whole from that one row.
	if !strings.Contains(got, `"newer"`) || !strings.Contains(got, `"code": "0"`) {
		t.Errorf("got %s, want the newer result object", got)
	}

	if _, err := GetPaymentRequestObjectFromLog("paycell", paymentID, "missing"); !errors.Is(err, ErrLogValueNotFound) {
		t.Errorf("missing key: err = %v, want ErrLogValueNotFound", err)
	}
	if _, err := GetPaymentRequestObjectFromLog("paycell", paymentID+"-none", "result"); !errors.Is(err, ErrLogValueNotFound) {
		t.Errorf("unknown payment: err = %v, want ErrLogValueNotFound", err)
	}
}

func TestGetThreeDCallbackRequest(t *testing.T) {
	requireTestDB(t)
	session := fmt.Sprintf("logcb-%d", time.Now().UnixNano())
	body := func(paymentID, marker string) string {
		return fmt.Sprintf(`{"paymentId":%q,"marker":%q}`, paymentID, marker)
	}

	// LogError leaves callback rows with payment_id = ''; they must still be found.
	insertPaycellLogRowAt(t, Complete3DEndpoint, "", body(session, "older"))
	insertPaycellLogRowAt(t, Complete3DEndpoint, "", body(session, "newer"))
	insertPaycellLogRowAt(t, "/payment/status", session, body(session, "status"))
	insertPaycellLogRowAt(t, Complete3DEndpoint, "", body(session+"-other", "other"))

	got, err := GetThreeDCallbackRequest("paycell", session)
	if err != nil {
		t.Fatalf("GetThreeDCallbackRequest: %v", err)
	}
	if !strings.Contains(got, `"newer"`) {
		t.Errorf("got %s, want the newest callback row of this session", got)
	}

	if _, err := GetThreeDCallbackRequest("paycell", session+"-none"); !errors.Is(err, ErrLogValueNotFound) {
		t.Errorf("no callback: err = %v, want ErrLogValueNotFound", err)
	}
}

func insertNkolayLogRow(t *testing.T, endpoint, paymentID, status, errorCode, responseJSON string) {
	t.Helper()
	var id int64
	err := config.App().DB.QueryRow(
		`INSERT INTO nkolay (tenant_id, payment_id, endpoint, status, error_code, response) VALUES (1, $1, $2, $3, $4, $5::jsonb) RETURNING id`,
		paymentID, endpoint, status, errorCode, responseJSON,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert log row: %v", err)
	}
	t.Cleanup(func() {
		if _, err := config.App().DB.Exec(`DELETE FROM nkolay WHERE id = $1`, id); err != nil {
			t.Errorf("delete log row %d: %v", id, err)
		}
	})
}

func TestGetThreeDStartOutcome(t *testing.T) {
	requireTestDB(t)
	ctx := context.Background()
	paymentID := fmt.Sprintf("gopay_%d", time.Now().UnixNano())

	insertNkolayLogRow(t, Start3DEndpoint, paymentID, "failed", "GENERAL_ERROR", `{"message":"older"}`)
	insertNkolayLogRow(t, Start3DEndpoint, paymentID, "failed", "GENERAL_ERROR", `{"message":"İşlem Başarısız."}`)
	// Status queries log under the same payment_id and must not be read as the start.
	insertNkolayLogRow(t, "/payment/status", paymentID, "", "STATUS_ERROR", `{"message":"status"}`)

	got, err := GetThreeDStartOutcome(ctx, "nkolay", paymentID)
	if err != nil {
		t.Fatalf("GetThreeDStartOutcome: %v", err)
	}
	want := LoggedOutcome{Status: "failed", ErrorCode: "GENERAL_ERROR", Message: "İşlem Başarısız."}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}

	noMessage := paymentID + "-nomsg"
	insertNkolayLogRow(t, Start3DEndpoint, noMessage, "failed", "", `{}`)
	if got, err := GetThreeDStartOutcome(ctx, "nkolay", noMessage); err != nil || got != (LoggedOutcome{Status: "failed"}) {
		t.Errorf("row without message: got %+v, %v", got, err)
	}

	if _, err := GetThreeDStartOutcome(ctx, "nkolay", paymentID+"-none"); !errors.Is(err, ErrLogValueNotFound) {
		t.Errorf("unknown payment: err = %v, want ErrLogValueNotFound", err)
	}
}

// Uses the yapikredi table, so a gopay.sql without it fails here in CI.
func TestGetThreeDCompleteOutcome(t *testing.T) {
	requireTestDB(t)
	ctx := context.Background()
	paymentID := fmt.Sprintf("GP%018d", time.Now().UnixNano()%1e18)

	insert := func(endpoint, status, errorCode, responseJSON string) {
		t.Helper()
		var id int64
		err := config.App().DB.QueryRow(
			`INSERT INTO yapikredi (tenant_id, payment_id, endpoint, status, error_code, response) VALUES (1, $1, $2, $3, $4, $5::jsonb) RETURNING id`,
			paymentID, endpoint, status, errorCode, responseJSON,
		).Scan(&id)
		if err != nil {
			t.Fatalf("insert log row: %v", err)
		}
		t.Cleanup(func() {
			if _, err := config.App().DB.Exec(`DELETE FROM yapikredi WHERE id = $1`, id); err != nil {
				t.Errorf("delete log row %d: %v", id, err)
			}
		})
	}

	insert(Start3DEndpoint, "pending", "", `{"message":"start"}`)
	if _, err := GetThreeDCompleteOutcome(ctx, "yapikredi", paymentID); !errors.Is(err, ErrLogValueNotFound) {
		t.Errorf("start row read as the callback: err = %v", err)
	}

	insert(Complete3DEndpoint, "failed", "3D_AUTH_FAILED", `{"message":"Not authenticated"}`)
	got, err := GetThreeDCompleteOutcome(ctx, "yapikredi", paymentID)
	if err != nil {
		t.Fatalf("GetThreeDCompleteOutcome: %v", err)
	}
	if want := (LoggedOutcome{Status: "failed", ErrorCode: "3D_AUTH_FAILED", Message: "Not authenticated"}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}

	// The start reader still sees only its own row.
	if start, err := GetThreeDStartOutcome(ctx, "yapikredi", paymentID); err != nil || start.Message != "start" {
		t.Errorf("start outcome = %+v, %v", start, err)
	}
}

func TestGetProviderNestedRequestValueFromLog_NotFoundSentinel(t *testing.T) {
	requireTestDB(t)
	paymentID := fmt.Sprintf("lognested-%d", time.Now().UnixNano())
	insertPaycellLogRow(t, paymentID, `{"getThreeDSessionRequest":{"merchantCode":"9998"}}`)

	got, err := GetProviderNestedRequestValueFromLog("paycell", paymentID, "getThreeDSessionRequest", "merchantCode")
	if err != nil || got != "9998" {
		t.Fatalf("got %q, %v; want 9998", got, err)
	}

	_, err = GetProviderNestedRequestValueFromLog("paycell", paymentID, "providerProvisionRequest", "referenceNumber")
	if !errors.Is(err, ErrLogValueNotFound) {
		t.Fatalf("err = %v, want ErrLogValueNotFound", err)
	}
	// Callers and logs read this text; wrapping the sentinel must not change it.
	if err.Error() != "nested key providerProvisionRequest.referenceNumber not found" {
		t.Errorf("message = %q", err.Error())
	}
}

// The payer posts the callback, so a key on a callback row is never read: not at the top level (rows
// logged before CallbackFormKey) and not under it. The start row's value wins.
func TestRecursiveLookupSkipsCallbackRows(t *testing.T) {
	requireTestDB(t)
	paymentID := fmt.Sprintf("cbform-%d", time.Now().UnixNano())
	insertPaycellLogRowAt(t, Start3DEndpoint, paymentID, `{"getThreeDSessionRequest":{"cardToken":"start-token","msisdn":"5550000000"}}`)
	insertPaycellLogRowAt(t, Complete3DEndpoint, paymentID, fmt.Sprintf(
		`{"paymentId":%q,"cardToken":"forged-top","callbackForm":{"msisdn":"forged-form","savedCardId":"forged-card"}}`, paymentID))

	for key, want := range map[string]string{"cardToken": "start-token", "msisdn": "5550000000"} {
		if got, err := GetProviderRequestFromLogWithPaymentID("paycell", paymentID, key); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q from the start row", key, got, err, want)
		}
	}
	if got, err := GetProviderRequestFromLogWithPaymentID("paycell", paymentID, "savedCardId"); err == nil {
		t.Errorf("savedCardId = %q, found only on the callback row; want not found", got)
	}
}

// A provision sent from a 3D callback that then failed is logged only on the callback row, whose
// payment_id LogError blanked; status, cancel and refund must still find it there.
func TestPaymentLookupsReadTheBlankedCallbackRow(t *testing.T) {
	requireTestDB(t)
	paymentID := fmt.Sprintf("blanked-cb-%d", time.Now().UnixNano())
	insertPaycellLogRowAt(t, Start3DEndpoint, paymentID, `{"getThreeDSessionRequest":{"merchantCode":"9998"}}`)
	insertPaycellLogRowAt(t, Complete3DEndpoint, "", fmt.Sprintf(
		`{"paymentId":%q,"providerProvisionRequest":{"referenceNumber":"R-1"},"getThreeDSessionResultResponse":{"mdStatus":"1"}}`, paymentID))
	// Only callback rows are read by request->>'paymentId'.
	insertPaycellLogRowAt(t, "/payment/status", "", fmt.Sprintf(
		`{"paymentId":%q,"providerProvisionRequest":{"referenceNumber":"R-WRONG"}}`, paymentID))

	if _, err := GetProviderNestedRequestValueFromLog("paycell", paymentID, "providerProvisionRequest", "referenceNumber"); !errors.Is(err, ErrLogValueNotFound) {
		t.Fatalf("payment_id lookup err = %v; the fixture no longer models a blanked callback", err)
	}
	if got, err := GetPaymentNestedRequestValueFromLog("paycell", paymentID, "providerProvisionRequest", "referenceNumber"); err != nil || got != "R-1" {
		t.Errorf("provision reference = %q, %v; want R-1 from the callback row", got, err)
	}
	if got, err := GetPaymentRequestObjectFromLog("paycell", paymentID, "getThreeDSessionResultResponse"); err != nil || !strings.Contains(got, `"mdStatus"`) {
		t.Errorf("3D result = %q, %v; want the callback row's object", got, err)
	}
	if got, err := GetPaymentNestedRequestValueFromLog("paycell", paymentID, "getThreeDSessionRequest", "merchantCode"); err != nil || got != "9998" {
		t.Errorf("start row value = %q, %v; want 9998 through payment_id", got, err)
	}
	if _, err := GetPaymentNestedRequestValueFromLog("paycell", paymentID+"-other", "providerProvisionRequest", "referenceNumber"); !errors.Is(err, ErrLogValueNotFound) {
		t.Errorf("another payment's lookup err = %v, want ErrLogValueNotFound", err)
	}
}

// A provider that hangs uses up the request deadline; the error must still land on the log row, or
// the row keeps no response at all (110 Paycell rows on 2026-12-03).
func TestLogErrorLandsAfterTheRequestDeadline(t *testing.T) {
	requireTestDB(t)
	l := NewDBPaymentLogger(config.App().DB)
	logID, err := l.LogRequest(context.Background(), 1, "paycell", "POST", "/test", map[string]any{"paymentId": "deadline-test"}, "", "")
	if err != nil {
		t.Fatalf("LogRequest: %v", err)
	}
	t.Cleanup(func() {
		if _, err := config.App().DB.Exec(`DELETE FROM paycell WHERE id = $1`, logID); err != nil {
			t.Errorf("delete log row %d: %v", logID, err)
		}
	})

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := l.LogError(expired, logID, "PROVIDER_ERROR", "provider did not answer", 30000); err != nil {
		t.Fatalf("LogError with an expired context: %v", err)
	}

	var code, message string
	err = config.App().DB.QueryRow(
		`SELECT coalesce(error_code, ''), coalesce(response->>'message', '') FROM paycell WHERE id = $1`, logID,
	).Scan(&code, &message)
	if err != nil {
		t.Fatalf("read log row: %v", err)
	}
	if code != "PROVIDER_ERROR" || message != "provider did not answer" {
		t.Fatalf("row error_code = %q, message = %q; want the logged error", code, message)
	}
}
