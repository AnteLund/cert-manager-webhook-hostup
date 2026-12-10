//go:build conformance

package main

import (
	"os"
	"testing"

	acmetest "github.com/cert-manager/cert-manager/test/acme"

	"github.com/AnteLund/cert-manager-webhook-hostup/internal/solver"
)

// TestConformance runs cert-manager's DNS-01 conformance suite against the real
// Hostup API. It creates and deletes TXT records in TEST_ZONE_NAME, so use a
// zone where that is harmless. See testdata/hostup/README.md.
func TestConformance(t *testing.T) {
	zone := os.Getenv("TEST_ZONE_NAME")
	if zone == "" {
		t.Skip("TEST_ZONE_NAME is not set")
	}
	fixture := acmetest.NewFixture(solver.New(nil, nil),
		acmetest.SetResolvedZone(zone),
		acmetest.SetAllowAmbientCredentials(false),
		acmetest.SetManifestPath("testdata/hostup"),
		acmetest.SetDNSServer(envOr("TEST_DNS_SERVER", "1.1.1.1:53")),
		acmetest.SetUseAuthoritative(false),
		// Also run the test that deleting one record keeps others at the same
		// name, as when a wildcard and its apex are validated together.
		acmetest.SetStrict(true),
	)
	fixture.RunConformance(t)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
