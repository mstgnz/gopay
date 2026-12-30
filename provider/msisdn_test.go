package provider

import "testing"

func TestNormalizeMSISDN(t *testing.T) {
	for in, want := range map[string]string{
		"5551234567":          "5551234567",
		" 5551234567 ":        "5551234567",
		"05551234567":         "5551234567",
		"905551234567":        "5551234567",
		"+905551234567":       "5551234567",
		"00905551234567":      "5551234567",
		"+90 (555) 123 45 67": "5551234567",
		"0555-123-45-67":      "5551234567",
		"9055512345":          "9055512345", // ten digits already: the 90 is part of the number
		"123":                 "123",
		"":                    "",
	} {
		if got := NormalizeMSISDN(in); got != want {
			t.Errorf("NormalizeMSISDN(%q) = %q, want %q", in, got, want)
		}
	}
}
