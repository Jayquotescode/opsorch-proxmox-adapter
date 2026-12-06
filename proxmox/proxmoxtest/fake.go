// Package proxmoxtest provides a fake Proxmox VE API server for tests.
package proxmoxtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
)

// TokenID and TokenSecret are the credentials the fake accepts.
const (
	TokenID     = "opsorch@pve!test"
	TokenSecret = "secret-uuid"
)

// Request is a request the fake received.
type Request struct {
	Path  string // without the /api2/json prefix
	Query url.Values
}

// Server is a fake Proxmox API. Routes maps a path (without /api2/json) to
// the value returned in "data".
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	Routes   map[string]any
	Requests []Request
}

// New starts a fake server with the given routes.
func New(routes map[string]any) *Server {
	s := &Server{Routes: routes}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// Config returns an adapter config pointing at the fake.
func (s *Server) Config(extra map[string]any) map[string]any {
	cfg := map[string]any{"apiURL": s.URL, "tokenID": TokenID, "tokenSecret": TokenSecret}
	for k, v := range extra {
		cfg[k] = v
	}
	return cfg
}

// Calls returns the requests made to path.
func (s *Server) Calls(path string) []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Request
	for _, r := range s.Requests {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "PVEAPIToken="+TokenID+"="+TokenSecret {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"data":null}`))
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	s.mu.Lock()
	s.Requests = append(s.Requests, Request{Path: path, Query: r.URL.Query()})
	data, ok := s.Routes[path]
	s.mu.Unlock()
	if !ok {
		http.Error(w, `{"data":null}`, http.StatusNotImplemented)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}
