// Package hostup is a minimal client for the DNS part of the Hostup API
// (https://developer.hostup.se). It covers what an ACME DNS-01 solver needs:
// finding a zone, listing TXT records, creating one and deleting one.
package hostup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the public Hostup API.
const DefaultBaseURL = "https://cloud.hostup.se/api/v2"

// Client talks to the Hostup API with one API key.
type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	// sleep is replaceable so tests do not wait for real back-off.
	sleep func(context.Context, time.Duration) error
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL points the client at another API root, such as a test server.
func WithBaseURL(u string) Option {
	return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithHTTPClient replaces the default HTTP client.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) { c.httpClient = h }
}

// NewClient returns a client authenticating with apiKey.
func NewClient(apiKey string, opts ...Option) *Client {
	c := &Client{
		baseURL:    DefaultBaseURL,
		apiKey:     apiKey,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		sleep:      sleepContext,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Zone is a DNS zone on the account.
type Zone struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Kind   string `json:"kind"`
}

// Record is a DNS record in a zone. Name is fully qualified.
type Record struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Name  string `json:"name"`
	Value string `json:"value"`
	TTL   int    `json:"ttl"`
}

// APIError is a non-2xx answer from the API.
type APIError struct {
	Status    int
	Code      string
	Detail    string
	RequestID string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("hostup: HTTP %d", e.Status)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	if e.RequestID != "" {
		msg += " (request " + e.RequestID + ")"
	}
	return msg
}

// ErrZoneNotFound means the key cannot see a zone with the requested name.
var ErrZoneNotFound = errors.New("hostup: zone not found")

// FindZone returns the zone with exactly this name.
func (c *Client) FindZone(ctx context.Context, name string) (*Zone, error) {
	name = normalize(name)
	var out struct {
		Data []Zone `json:"data"`
	}
	q := url.Values{"name": {name}}
	if err := c.do(ctx, http.MethodGet, "/dns-zones?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	for i := range out.Data {
		if normalize(out.Data[i].Name) == name {
			return &out.Data[i], nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrZoneNotFound, name)
}

// ListTXT returns the TXT records whose owner name is fqdn.
func (c *Client) ListTXT(ctx context.Context, zoneID, fqdn string) ([]Record, error) {
	fqdn = normalize(fqdn)
	var out struct {
		Records []Record `json:"records"`
	}
	q := url.Values{"type": {"TXT"}, "name": {fqdn}}
	if err := c.do(ctx, http.MethodGet, "/dns-zones/"+url.PathEscape(zoneID)+"/records?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	// The API filters by name already; checking again guards against a filter
	// that is ignored or matches more loosely than documented.
	records := out.Records[:0]
	for _, r := range out.Records {
		if strings.EqualFold(r.Type, "TXT") && normalize(r.Name) == fqdn {
			r.Value = UnquoteTXT(r.Value)
			records = append(records, r)
		}
	}
	return records, nil
}

// CreateTXT adds a TXT record. name is relative to the zone ("@" for the apex).
// Creating a record identical to an existing one returns the existing record.
func (c *Client) CreateTXT(ctx context.Context, zoneID, name, value string, ttl int) (*Record, error) {
	body := map[string]any{"type": "TXT", "name": name, "value": value, "ttl": ttl}
	var out Record
	if err := c.do(ctx, http.MethodPost, "/dns-zones/"+url.PathEscape(zoneID)+"/records", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteRecord removes a record. The API answers 204 even for an unknown ID,
// so callers that need certainty must list the records again.
func (c *Client) DeleteRecord(ctx context.Context, zoneID, recordID string) error {
	return c.do(ctx, http.MethodDelete, "/dns-zones/"+url.PathEscape(zoneID)+"/records/"+url.PathEscape(recordID), nil, nil)
}

// maxAttempts bounds retries. Only answers that the API documents as "nothing
// changed" are retried: 429 for every method, and 502/503 for reads. A 500 is
// not retried because an exhausted key limit answers 500 and asks clients to
// wait five minutes; cert-manager's own back-off handles that.
const maxAttempts = 4

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}

	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
		req.Header.Set("Accept", "application/json")
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("hostup: %s %s: %w", method, path, err)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("hostup: %s %s: %w", method, path, err)
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out == nil || len(data) == 0 {
				return nil
			}
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("hostup: %s %s: decoding response: %w", method, path, err)
			}
			return nil
		}

		apiErr := parseError(resp.StatusCode, data)
		retryable := resp.StatusCode == http.StatusTooManyRequests ||
			(method == http.MethodGet && (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable))
		if !retryable || attempt == maxAttempts {
			return apiErr
		}
		wait := retryAfter(resp.Header.Get("Retry-After"))
		if wait == 0 {
			wait = time.Duration(1<<(attempt-1)) * time.Second
		}
		if err := c.sleep(ctx, wait); err != nil {
			return apiErr
		}
	}
}

func parseError(status int, data []byte) *APIError {
	e := &APIError{Status: status}
	// RFC 7807 problem details, or the older {"error","message","code"} shape.
	var body struct {
		Code      string `json:"code"`
		Detail    string `json:"detail"`
		Title     string `json:"title"`
		Message   string `json:"message"`
		RequestID string `json:"requestId"`
	}
	if json.Unmarshal(data, &body) == nil {
		e.Code = body.Code
		e.RequestID = body.RequestID
		for _, s := range []string{body.Detail, body.Message, body.Title} {
			if s != "" {
				e.Detail = s
				break
			}
		}
	}
	return e
}

// retryAfter caps the wait so a misbehaving header cannot stall a challenge.
func retryAfter(h string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(h))
	if err != nil || secs <= 0 {
		return 0
	}
	return min(time.Duration(secs)*time.Second, time.Minute)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func normalize(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

// UnquoteTXT strips the quotes a DNS server may add around TXT strings and
// joins split strings back together.
func UnquoteTXT(v string) string {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, `"`) || !strings.HasSuffix(v, `"`) || len(v) < 2 {
		return v
	}
	parts := strings.Split(v[1:len(v)-1], `" "`)
	return strings.Join(parts, "")
}
