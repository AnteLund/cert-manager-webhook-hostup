package solver

import (
	"strings"
	"testing"

	"github.com/cert-manager/cert-manager/pkg/acme/webhook/apis/acme/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	extapi "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	"github.com/AnteLund/cert-manager-webhook-hostup/internal/hostup/fake"
)

const apiKey = "sk_live_test"

func setup(t *testing.T, zones ...string) (*Solver, *fake.Server) {
	t.Helper()
	srv := fake.New(apiKey, zones...)
	t.Cleanup(srv.Close)
	kube := kubefake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "hostup", Namespace: "cert-manager"},
		Data:       map[string][]byte{"api-key": []byte(apiKey + "\n")},
	})
	return New(kube, nil), srv
}

func challenge(srv *fake.Server, fqdn, zone, key, extra string) *v1alpha1.ChallengeRequest {
	cfg := `{"apiKeySecretRef":{"name":"hostup","key":"api-key"},"baseURL":"` + srv.URL() + `"` + extra + `}`
	return &v1alpha1.ChallengeRequest{
		ResolvedFQDN:      fqdn,
		ResolvedZone:      zone,
		Key:               key,
		ResourceNamespace: "cert-manager",
		Config:            &extapi.JSON{Raw: []byte(cfg)},
	}
}

func TestPresentIsIdempotent(t *testing.T) {
	s, srv := setup(t, "example.com")
	ch := challenge(srv, "_acme-challenge.www.example.com.", "example.com.", "key-1", "")

	for range 2 {
		if err := s.Present(ch); err != nil {
			t.Fatal(err)
		}
	}
	recs := srv.Records("example.com")
	if len(recs) != 1 || recs[0].Name != "_acme-challenge.www.example.com" || recs[0].Value != "key-1" || recs[0].TTL != 60 {
		t.Fatalf("unexpected records %+v", recs)
	}
}

func TestWildcardAndApexChallengesCoexist(t *testing.T) {
	s, srv := setup(t, "example.com")
	wildcard := challenge(srv, "_acme-challenge.example.com.", "example.com.", "key-wildcard", "")
	apex := challenge(srv, "_acme-challenge.example.com.", "example.com.", "key-apex", "")

	if err := s.Present(wildcard); err != nil {
		t.Fatal(err)
	}
	if err := s.Present(apex); err != nil {
		t.Fatal(err)
	}
	if got := len(srv.Records("example.com")); got != 2 {
		t.Fatalf("want 2 records, got %d", got)
	}

	if err := s.CleanUp(wildcard); err != nil {
		t.Fatal(err)
	}
	recs := srv.Records("example.com")
	if len(recs) != 1 || recs[0].Value != "key-apex" {
		t.Fatalf("CleanUp removed the wrong record: %+v", recs)
	}

	// A repeated CleanUp finds nothing and succeeds.
	if err := s.CleanUp(wildcard); err != nil {
		t.Fatal(err)
	}
}

func TestCleanUpFailsWhenDeleteIsSilentlyIgnored(t *testing.T) {
	s, srv := setup(t, "example.com")
	ch := challenge(srv, "_acme-challenge.example.com.", "example.com.", "key-1", "")
	if err := s.Present(ch); err != nil {
		t.Fatal(err)
	}
	srv.IgnoreDeletes = true

	if err := s.CleanUp(ch); err == nil || !strings.Contains(err.Error(), "still present") {
		t.Fatalf("want still-present error, got %v", err)
	}
}

func TestZoneOverrideForDelegatedChallenge(t *testing.T) {
	// _acme-challenge.example.com is a CNAME to example.com.acme.example.net,
	// a zone at Hostup; cert-manager resolved a zone at another provider.
	s, srv := setup(t, "acme.example.net")
	ch := challenge(srv, "example.com.acme.example.net.", "example.net.", "key-1", `,"zone":"acme.example.net","ttl":120`)

	if err := s.Present(ch); err != nil {
		t.Fatal(err)
	}
	recs := srv.Records("acme.example.net")
	if len(recs) != 1 || recs[0].Name != "example.com.acme.example.net" || recs[0].TTL != 120 {
		t.Fatalf("unexpected records %+v", recs)
	}
}

func TestApexRecord(t *testing.T) {
	s, srv := setup(t, "acme.example.net")
	ch := challenge(srv, "acme.example.net.", "acme.example.net.", "key-1", "")
	if err := s.Present(ch); err != nil {
		t.Fatal(err)
	}
	if recs := srv.Records("acme.example.net"); len(recs) != 1 || recs[0].Name != "acme.example.net" {
		t.Fatalf("unexpected records %+v", srv.Records("acme.example.net"))
	}
}

func TestErrors(t *testing.T) {
	s, srv := setup(t, "example.com")
	cases := map[string]*v1alpha1.ChallengeRequest{
		"is not in zone":      challenge(srv, "_acme-challenge.other.org.", "example.com.", "k", ""),
		"zone not found":      challenge(srv, "_acme-challenge.missing.com.", "missing.com.", "k", ""),
		"ttl must be between": challenge(srv, "_acme-challenge.example.com.", "example.com.", "k", `,"ttl":30`),
		"no key \"missing\"":  challenge(srv, "_acme-challenge.example.com.", "example.com.", "k", `,"apiKeySecretRef":{"name":"hostup","key":"missing"}`),
		"reading Secret":      challenge(srv, "_acme-challenge.example.com.", "example.com.", "k", `,"apiKeySecretRef":{"name":"absent","key":"api-key"}`),
	}
	cases["apiKeySecretRef.name"] = &v1alpha1.ChallengeRequest{
		ResolvedFQDN: "_acme-challenge.example.com.", ResolvedZone: "example.com.", ResourceNamespace: "cert-manager",
		Config: &extapi.JSON{Raw: []byte(`{"apiKeySecretRef":{"name":"hostup"}}`)},
	}
	cases["solver config is required"] = &v1alpha1.ChallengeRequest{ResolvedFQDN: "_acme-challenge.example.com.", ResolvedZone: "example.com."}

	for want, ch := range cases {
		if err := s.Present(ch); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Present: want error containing %q, got %v", want, err)
		}
	}
	if got := len(srv.Records("example.com")); got != 0 {
		t.Fatalf("no record should be created, got %d", got)
	}
}

func TestWrongAPIKeyIsReported(t *testing.T) {
	srv := fake.New("sk_other")
	t.Cleanup(srv.Close)
	kube := kubefake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "hostup", Namespace: "cert-manager"},
		Data:       map[string][]byte{"api-key": []byte(apiKey)},
	})
	err := New(kube, nil).Present(challenge(srv, "_acme-challenge.example.com.", "example.com.", "k", ""))
	if err == nil || !strings.Contains(err.Error(), "HTTP 401 unauthorized") {
		t.Fatalf("want 401, got %v", err)
	}
}

func TestInitializeRebuildsClientForNewAPIServer(t *testing.T) {
	s := New(nil, nil)
	if err := s.Initialize(&rest.Config{Host: "https://first.example"}, nil); err != nil {
		t.Fatal(err)
	}
	first := s.kube
	if err := s.Initialize(&rest.Config{Host: "https://second.example"}, nil); err != nil {
		t.Fatal(err)
	}
	if s.kube == first {
		t.Fatal("Initialize kept the client for the previous API server")
	}
}
