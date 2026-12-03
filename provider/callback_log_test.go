package provider

import (
	"maps"
	"slices"
	"testing"
)

// The payer's browser posts the callback form, so its fields, including ones named like GoPay's own
// keys, must land only under CallbackFormKey on the log row.
func TestCallbackLogRequestKeepsThePayerFormApart(t *testing.T) {
	form := map[string]string{
		"state":                    "tok",
		"paymentId":                "forged-payment",
		"cardToken":                "forged-token",
		"providerProvisionRequest": `{"referenceNumber":"forged"}`,
	}
	posted := maps.Clone(form)
	gopay := map[string]string{"paymentId": "P1", "amount": "10.50", "currency": "TRY", "clientIp": "1.2.3.4"}

	got := callbackLogRequest(gopay, form)

	keys := slices.Sorted(maps.Keys(got))
	if want := []string{"amount", CallbackFormKey, "clientIp", "currency", "paymentId"}; !slices.Equal(keys, want) {
		t.Fatalf("top-level keys %v, want %v", keys, want)
	}
	for k, v := range gopay {
		if got[k] != v {
			t.Errorf("%s = %v, want GoPay's %q", k, got[k], v)
		}
	}
	if logged, ok := got[CallbackFormKey].(map[string]string); !ok || !maps.Equal(logged, posted) {
		t.Errorf("callback form %v, want the payer's fields unchanged", got[CallbackFormKey])
	}
}
