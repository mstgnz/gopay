package gopay

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// The runtime image is built from scratch, which has no root certificates. Without this file every
// provider client that verifies TLS fails with "certificate signed by unknown authority".
func TestRuntimeImageCarriesRootCertificates(t *testing.T) {
	const bundle = "/etc/ssl/certs/ca-certificates.crt"

	content, err := os.ReadFile("dockerfile")
	if err != nil {
		t.Fatalf("read dockerfile: %v", err)
	}

	stages, copied := 0, false
	for line := range strings.Lines(string(content)) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			// Only the last stage ships, so a copy in an earlier one does not count.
			stages++
			copied = false
		case "COPY":
			if slices.Equal(fields[1:], []string{"--from=builder", bundle, bundle}) {
				copied = true
			}
		}
	}
	if stages < 2 {
		t.Fatalf("dockerfile has %d stages, expected a builder and a runtime stage", stages)
	}
	if !copied {
		t.Errorf("the runtime stage does not copy %s from the builder", bundle)
	}
}
