// Package fake is an in-memory stand-in for the DNS endpoints of the Hostup
// API, following the documented behaviour, for tests.
package fake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// Record is a stored DNS record. Name is fully qualified.
type Record struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Name  string `json:"name"`
	Value string `json:"value"`
	TTL   int    `json:"ttl"`
}

// Response is a canned answer returned instead of the normal handling.
type Response struct {
	Status     int
	RetryAfter string
	Body       string
}

// Server fakes the Hostup API for one API key.
type Server struct {
	*httptest.Server
	APIKey string

	mu     sync.Mutex
	zones  map[string]string // id -> name
	recs   map[string][]Record
	nextID int
	// queued answers per "METHOD" consumed before normal handling.
	queued map[string][]Response
	// IgnoreDeletes makes DELETE answer 204 without deleting, as Hostup does
	// for a record ID that is not in the zone.
	IgnoreDeletes bool
	// Requests counts requests per "METHOD".
	Requests map[string]int
}

// New starts a fake server holding the given zone names.
func New(apiKey string, zones ...string) *Server {
	s := &Server{
		APIKey:   apiKey,
		zones:    map[string]string{},
		recs:     map[string][]Record{},
		queued:   map[string][]Response{},
		Requests: map[string]int{},
	}
	for i, z := range zones {
		id := fmt.Sprintf("zone_%d", i+1)
		s.zones[id] = z
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// URL returns the API root to pass to the client.
func (s *Server) URL() string { return s.Server.URL + "/api/v2" }

// Queue makes the next request with this method return r.
func (s *Server) Queue(method string, r Response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued[method] = append(s.queued[method], r)
}

// Records returns the records stored for a zone name.
func (s *Server) Records(zone string) []Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, name := range s.zones {
		if name == zone {
			return append([]Record(nil), s.recs[id]...)
		}
	}
	return nil
}

// Add stores a record directly, as if created outside the solver.
func (s *Server) Add(zone string, r Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, name := range s.zones {
		if name == zone {
			s.nextID++
			r.ID = fmt.Sprintf("drr_%d", s.nextID)
			s.recs[id] = append(s.recs[id], r)
		}
	}
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Requests[r.Method]++

	if q := s.queued[r.Method]; len(q) > 0 {
		s.queued[r.Method] = q[1:]
		if q[0].RetryAfter != "" {
			w.Header().Set("Retry-After", q[0].RetryAfter)
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(q[0].Status)
		_, _ = w.Write([]byte(q[0].Body))
		return
	}

	if r.Header.Get("Authorization") != "Bearer "+s.APIKey {
		problem(w, http.StatusUnauthorized, "unauthorized", "Invalid API key.")
		return
	}

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v2/"), "/")
	switch {
	case r.Method == http.MethodGet && len(parts) == 1 && parts[0] == "dns-zones":
		s.listZones(w, r)
	case len(parts) >= 3 && parts[0] == "dns-zones" && parts[2] == "records":
		zone, ok := s.zones[parts[1]]
		if !ok {
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			problem(w, http.StatusNotFound, "dns_zone_not_found", "DNS zone not found.")
			return
		}
		switch {
		case r.Method == http.MethodGet && len(parts) == 3:
			s.listRecords(w, r, parts[1], zone)
		case r.Method == http.MethodPost && len(parts) == 3:
			s.createRecord(w, r, parts[1], zone)
		case r.Method == http.MethodDelete && len(parts) == 4:
			s.deleteRecord(w, parts[1], parts[3])
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *Server) listZones(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	type zone struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Status string `json:"status"`
		Kind   string `json:"kind"`
	}
	data := []zone{}
	for id, z := range s.zones {
		if name == "" || name == z {
			data = append(data, zone{ID: id, Name: z, Status: "active", Kind: "linked"})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "hasMore": false, "nextCursor": nil})
}

func (s *Server) listRecords(w http.ResponseWriter, r *http.Request, id, zone string) {
	typ := r.URL.Query().Get("type")
	name := r.URL.Query().Get("name")
	switch {
	case name == "@":
		name = zone
	case name != "" && name != zone && !strings.HasSuffix(name, "."+zone):
		name += "." + zone
	}
	out := []Record{}
	for _, rec := range s.recs[id] {
		if (typ == "" || rec.Type == typ) && (name == "" || rec.Name == name) {
			out = append(out, rec)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"zone": map[string]any{"id": id, "name": zone, "status": "active"}, "records": out})
}

func (s *Server) createRecord(w http.ResponseWriter, r *http.Request, id, zone string) {
	var body struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Value string `json:"value"`
		TTL   int    `json:"ttl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		problem(w, http.StatusBadRequest, "invalid_request", "Malformed JSON.")
		return
	}
	if body.Type != "TXT" || strings.HasSuffix(body.Name, zone) || strings.HasPrefix(body.Value, `"`) || body.TTL < 60 || body.TTL > 86400 {
		problem(w, http.StatusBadRequest, "invalid_request", "Validation failed.")
		return
	}
	fqdn := zone
	if body.Name != "" && body.Name != "@" {
		fqdn = body.Name + "." + zone
	}
	for _, rec := range s.recs[id] {
		if rec.Type == body.Type && rec.Name == fqdn && rec.Value == body.Value {
			writeJSON(w, http.StatusCreated, rec)
			return
		}
	}
	s.nextID++
	rec := Record{ID: fmt.Sprintf("drr_%d", s.nextID), Type: body.Type, Name: fqdn, Value: body.Value, TTL: body.TTL}
	s.recs[id] = append(s.recs[id], rec)
	writeJSON(w, http.StatusCreated, rec)
}

func (s *Server) deleteRecord(w http.ResponseWriter, id, recordID string) {
	if !s.IgnoreDeletes {
		kept := s.recs[id][:0]
		for _, rec := range s.recs[id] {
			if rec.ID != recordID {
				kept = append(kept, rec)
			}
		}
		s.recs[id] = kept
	}
	w.WriteHeader(http.StatusNoContent)
}

func problem(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "https://developer.hostup.se/errors/" + code, "title": http.StatusText(status),
		"status": status, "detail": detail, "code": code, "requestId": "req_test",
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
