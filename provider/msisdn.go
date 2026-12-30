package provider

import "strings"

// NormalizeMSISDN returns the 10-digit form of a Turkish phone number that is stored, matched and
// sent to providers. A number of any other length comes back as its digits, for the caller to refuse.
func NormalizeMSISDN(phone string) string {
	digits := strings.Map(func(r rune) rune {
		if r < '0' || r > '9' {
			return -1
		}
		return r
	}, phone)
	digits = strings.TrimPrefix(digits, "00")
	switch {
	case len(digits) == 12 && strings.HasPrefix(digits, "90"):
		return digits[2:]
	case len(digits) == 11 && digits[0] == '0':
		return digits[1:]
	}
	return digits
}
