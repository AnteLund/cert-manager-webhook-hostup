package hostup

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/AnteLund/cert-manager-webhook-hostup/internal/hostup/fake"
)

func newTestClient(t *testing.T, srv *fake.Server, key string) (*Client, *[]time.Duration) {
	t.Helper()
	var waits []time.Duration
	c := NewClient(key, WithBaseURL(srv.URL()))
	c.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	return c, &waits
}

func TestFindZone(t *testing.T) {
	srv := fake.New("sk_test", "example.com", "example.org")
	defer srv.Close()
	c, _ := newTestClient(t, srv, "sk_test")

	z, err := c.FindZone(context.Background(), "Example.com.")
	if err != nil {
		t.Fatal(err)
	}
	if z.Name != "example.com" || z.ID == "" {
		t.Fatalf("unexpected zone %+v", z)
	}

	if _, err := c.FindZone(context.Background(), "missing.com"); !errors.Is(err, ErrZoneNotFound) {
		t.Fatalf("want ErrZoneNotFound, got %v", err)
	}
}

func TestUnauthorizedKey(t *testing.T) {
	srv := fake.New("sk_test", "example.com")
	defer srv.Close()
	c, waits := newTestClient(t, srv, "sk_wrong")

	_, err := c.FindZone(context.Background(), "example.com")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized || apiErr.Code != "unauthorized" || apiErr.RequestID != "req_test" {
		t.Fatalf("want 401 unauthorized APIError, got %v", err)
	}
	if len(*waits) != 0 {
		t.Fatalf("401 must not be retried")
	}
}

func TestCreateListDelete(t *testing.T) {
	srv := fake.New("sk_test", "example.com")
	defer srv.Close()
	c, _ := newTestClient(t, srv, "sk_test")
	ctx := context.Background()
	z, _ := c.FindZone(ctx, "example.com")

	rec, err := c.CreateTXT(ctx, z.ID, "_acme-challenge.www", "token", 60)
	if err != nil {
		t.Fatal(err)
	}
	if rec.ID == "" || rec.Name != "_acme-challenge.www.example.com" {
		t.Fatalf("unexpected record %+v", rec)
	}

	list, err := c.ListTXT(ctx, z.ID, "_acme-challenge.www.example.com.")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Value != "token" {
		t.Fatalf("unexpected list %+v", list)
	}

	if err := c.DeleteRecord(ctx, z.ID, rec.ID); err != nil {
		t.Fatal(err)
	}
	if got := srv.Records("example.com"); len(got) != 0 {
		t.Fatalf("record not deleted: %+v", got)
	}
}

func TestListTXTUnquotesValues(t *testing.T) {
	srv := fake.New("sk_test", "example.com")
	defer srv.Close()
	srv.Add("example.com", fake.Record{Type: "TXT", Name: "_acme-challenge.example.com", Value: `"abc" "def"`, TTL: 60})
	srv.Add("example.com", fake.Record{Type: "TXT", Name: "other.example.com", Value: "x", TTL: 60})
	c, _ := newTestClient(t, srv, "sk_test")
	z, _ := c.FindZone(context.Background(), "example.com")

	list, err := c.ListTXT(context.Background(), z.ID, "_acme-challenge.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Value != "abcdef" {
		t.Fatalf("unexpected list %+v", list)
	}
}

func TestRetriesRateLimitWithRetryAfter(t *testing.T) {
	srv := fake.New("sk_test", "example.com")
	defer srv.Close()
	srv.Queue(http.MethodPost, fake.Response{Status: http.StatusTooManyRequests, RetryAfter: "3", Body: `{"code":"rate_limit_exceeded"}`})
	srv.Queue(http.MethodPost, fake.Response{Status: http.StatusTooManyRequests, Body: `{"code":"rate_limit_exceeded"}`})
	c, waits := newTestClient(t, srv, "sk_test")
	z, _ := c.FindZone(context.Background(), "example.com")

	if _, err := c.CreateTXT(context.Background(), z.ID, "_acme-challenge", "token", 60); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{3 * time.Second, 2 * time.Second}; len(*waits) != 2 || (*waits)[0] != want[0] || (*waits)[1] != want[1] {
		t.Fatalf("waits = %v, want %v", *waits, want)
	}
	if got := len(srv.Records("example.com")); got != 1 {
		t.Fatalf("want 1 record, got %d", got)
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	srv := fake.New("sk_test", "example.com")
	defer srv.Close()
	for range maxAttempts {
		srv.Queue(http.MethodGet, fake.Response{Status: http.StatusServiceUnavailable, Body: `{"code":"upstream_failed"}`})
	}
	c, waits := newTestClient(t, srv, "sk_test")

	_, err := c.FindZone(context.Background(), "example.com")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("want 503 APIError, got %v", err)
	}
	if len(*waits) != maxAttempts-1 {
		t.Fatalf("waits = %v", *waits)
	}
}

func TestDoesNotRetryServerErrorsOrChangesAfter503(t *testing.T) {
	cases := []struct {
		method string
		status int
	}{
		// An exhausted key limit answers 500; retrying would extend the lockout.
		{http.MethodGet, http.StatusInternalServerError},
		// A change that failed upstream may still have been applied.
		{http.MethodPost, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		srv := fake.New("sk_test", "example.com")
		srv.Queue(tc.method, fake.Response{Status: tc.status, Body: `{"error":"x","message":"Something failed","code":"INTERNAL"}`})
		c, waits := newTestClient(t, srv, "sk_test")

		var err error
		if tc.method == http.MethodGet {
			_, err = c.FindZone(context.Background(), "example.com")
		} else {
			_, err = c.CreateTXT(context.Background(), "zone_1", "_acme-challenge", "t", 60)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != tc.status || apiErr.Detail != "Something failed" {
			t.Fatalf("%s %d: unexpected error %v", tc.method, tc.status, err)
		}
		if len(*waits) != 0 {
			t.Fatalf("%s %d: must not retry", tc.method, tc.status)
		}
		srv.Close()
	}
}

func TestUnquoteTXT(t *testing.T) {
	for in, want := range map[string]string{
		`abc`:         "abc",
		`"abc"`:       "abc",
		`"ab" "cd"`:   "abcd",
		` "abc" `:     "abc",
		`"`:           `"`,
		`unbalanced"`: `unbalanced"`,
	} {
		if got := UnquoteTXT(in); got != want {
			t.Errorf("UnquoteTXT(%q) = %q, want %q", in, got, want)
		}
	}
}
