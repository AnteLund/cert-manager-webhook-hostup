// Package solver implements a cert-manager ACME DNS-01 webhook solver for
// DNS zones hosted at Hostup.
package solver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cert-manager/cert-manager/pkg/acme/webhook"
	"github.com/cert-manager/cert-manager/pkg/acme/webhook/apis/acme/v1alpha1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	extapi "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/AnteLund/cert-manager-webhook-hostup/internal/hostup"
)

// Name is the solver name issuers reference in their webhook stanza.
const Name = "hostup"

const (
	defaultTTL = 60
	minTTL     = 60
	maxTTL     = 86400
	// callTimeout bounds one Present or CleanUp, including retries after 429.
	callTimeout = 2 * time.Minute
)

// Config is the issuer's solver config (spec.acme.solvers[].dns01.webhook.config).
type Config struct {
	// APIKeySecretRef names the Secret key holding a Hostup API key with the
	// write:dns scope. The Secret is read from the Issuer's namespace, or from
	// cert-manager's cluster resource namespace for a ClusterIssuer.
	APIKeySecretRef cmmeta.SecretKeySelector `json:"apiKeySecretRef"`
	// Zone overrides the zone cert-manager resolved, for example when
	// _acme-challenge is delegated by CNAME to another zone at Hostup.
	Zone string `json:"zone,omitempty"`
	// TTL of the challenge record in seconds, 60 to 86400. Defaults to 60.
	TTL int `json:"ttl,omitempty"`
	// BaseURL overrides the Hostup API root. Intended for tests.
	BaseURL string `json:"baseURL,omitempty"`
}

// ClientFactory builds a Hostup client for one API key.
type ClientFactory func(apiKey, baseURL string) *hostup.Client

// Solver is the Hostup DNS-01 solver.
type Solver struct {
	kube kubernetes.Interface
	// injected is true when New was given a client, which Initialize keeps.
	injected  bool
	newClient ClientFactory
}

var _ webhook.Solver = (*Solver)(nil)

// New returns a solver. kube may be nil; Initialize then builds one from the
// config it is given.
func New(kube kubernetes.Interface, newClient ClientFactory) *Solver {
	if newClient == nil {
		newClient = defaultClient
	}
	return &Solver{kube: kube, injected: kube != nil, newClient: newClient}
}

func defaultClient(apiKey, baseURL string) *hostup.Client {
	var opts []hostup.Option
	if baseURL != "" {
		opts = append(opts, hostup.WithBaseURL(baseURL))
	}
	return hostup.NewClient(apiKey, opts...)
}

// Name implements webhook.Solver.
func (s *Solver) Name() string { return Name }

// Initialize implements webhook.Solver. It may be called again with another
// API server (cert-manager's conformance suite does), so the client is rebuilt
// each time.
func (s *Solver) Initialize(kubeClientConfig *rest.Config, _ <-chan struct{}) error {
	if s.injected {
		return nil
	}
	cl, err := kubernetes.NewForConfig(kubeClientConfig)
	if err != nil {
		return err
	}
	s.kube = cl
	return nil
}

// Present creates the challenge TXT record. Calling it again with the same
// challenge does nothing.
func (s *Solver) Present(ch *v1alpha1.ChallengeRequest) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()

	t, err := s.target(ctx, ch)
	if err != nil {
		return err
	}
	records, err := t.client.ListTXT(ctx, t.zoneID, t.fqdn)
	if err != nil {
		return fmt.Errorf("listing TXT records for %s: %w", t.fqdn, err)
	}
	for _, r := range records {
		if r.Value == ch.Key {
			return nil
		}
	}
	rec, err := t.client.CreateTXT(ctx, t.zoneID, t.relative, ch.Key, t.ttl)
	if err != nil {
		return fmt.Errorf("creating TXT record %s: %w", t.fqdn, err)
	}
	klog.InfoS("presented challenge", "fqdn", t.fqdn, "zone", t.zone, "record", rec.ID)
	return nil
}

// CleanUp deletes only the TXT record carrying this challenge's key, so
// concurrent challenges for the same name (a wildcard and its apex) survive.
func (s *Solver) CleanUp(ch *v1alpha1.ChallengeRequest) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()

	t, err := s.target(ctx, ch)
	if err != nil {
		return err
	}
	records, err := t.client.ListTXT(ctx, t.zoneID, t.fqdn)
	if err != nil {
		return fmt.Errorf("listing TXT records for %s: %w", t.fqdn, err)
	}
	deleted := 0
	for _, r := range records {
		if r.Value != ch.Key {
			continue
		}
		if err := t.client.DeleteRecord(ctx, t.zoneID, r.ID); err != nil {
			return fmt.Errorf("deleting TXT record %s (%s): %w", t.fqdn, r.ID, err)
		}
		deleted++
	}
	if deleted == 0 {
		return nil
	}

	// Hostup answers 204 even when nothing was deleted, so confirm.
	records, err = t.client.ListTXT(ctx, t.zoneID, t.fqdn)
	if err != nil {
		return fmt.Errorf("listing TXT records for %s: %w", t.fqdn, err)
	}
	for _, r := range records {
		if r.Value == ch.Key {
			return fmt.Errorf("TXT record %s (%s) is still present after deletion", t.fqdn, r.ID)
		}
	}
	klog.InfoS("cleaned up challenge", "fqdn", t.fqdn, "zone", t.zone, "records", deleted)
	return nil
}

type target struct {
	client   *hostup.Client
	zone     string
	zoneID   string
	fqdn     string
	relative string
	ttl      int
}

func (s *Solver) target(ctx context.Context, ch *v1alpha1.ChallengeRequest) (*target, error) {
	cfg, err := LoadConfig(ch.Config)
	if err != nil {
		return nil, err
	}
	apiKey, err := s.apiKey(ctx, cfg.APIKeySecretRef, ch.ResourceNamespace)
	if err != nil {
		return nil, err
	}

	zone := normalize(cfg.Zone)
	if zone == "" {
		zone = normalize(ch.ResolvedZone)
	}
	fqdn := normalize(ch.ResolvedFQDN)
	relative, err := relativeName(fqdn, zone)
	if err != nil {
		return nil, err
	}

	client := s.newClient(apiKey, cfg.BaseURL)
	z, err := client.FindZone(ctx, zone)
	if err != nil {
		return nil, fmt.Errorf("finding Hostup zone %s: %w", zone, err)
	}
	return &target{client: client, zone: zone, zoneID: z.ID, fqdn: fqdn, relative: relative, ttl: cfg.TTL}, nil
}

func (s *Solver) apiKey(ctx context.Context, ref cmmeta.SecretKeySelector, namespace string) (string, error) {
	if s.kube == nil {
		return "", errors.New("solver is not initialized")
	}
	secret, err := s.kube.CoreV1().Secrets(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading Secret %s/%s: %w", namespace, ref.Name, err)
	}
	key, ok := secret.Data[ref.Key]
	if !ok {
		return "", fmt.Errorf("secret %s/%s has no key %q", namespace, ref.Name, ref.Key)
	}
	apiKey := strings.TrimSpace(string(key))
	if apiKey == "" {
		return "", fmt.Errorf("secret %s/%s key %q is empty", namespace, ref.Name, ref.Key)
	}
	return apiKey, nil
}

// LoadConfig decodes and validates the solver config.
func LoadConfig(raw *extapi.JSON) (Config, error) {
	var cfg Config
	if raw == nil || len(raw.Raw) == 0 || string(raw.Raw) == "null" {
		return cfg, errors.New("solver config is required")
	}
	if err := json.Unmarshal(raw.Raw, &cfg); err != nil {
		return cfg, fmt.Errorf("decoding solver config: %w", err)
	}
	if cfg.APIKeySecretRef.Name == "" || cfg.APIKeySecretRef.Key == "" {
		return cfg, errors.New("solver config needs apiKeySecretRef.name and apiKeySecretRef.key")
	}
	if cfg.TTL == 0 {
		cfg.TTL = defaultTTL
	}
	if cfg.TTL < minTTL || cfg.TTL > maxTTL {
		return cfg, fmt.Errorf("solver config ttl must be between %d and %d", minTTL, maxTTL)
	}
	return cfg, nil
}

// relativeName turns a record name into the label Hostup expects, relative to
// its zone, with "@" for the apex.
func relativeName(fqdn, zone string) (string, error) {
	if zone == "" {
		return "", errors.New("no DNS zone resolved for the challenge")
	}
	if fqdn == zone {
		return "@", nil
	}
	if !strings.HasSuffix(fqdn, "."+zone) {
		return "", fmt.Errorf("record %s is not in zone %s; set the solver's zone to the zone that holds it", fqdn, zone)
	}
	return strings.TrimSuffix(fqdn, "."+zone), nil
}

func normalize(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}
