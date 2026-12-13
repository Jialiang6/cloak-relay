package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"cloakrelay/internal/config"
	"cloakrelay/internal/relay"
)

// Server exposes the loopback control API used by the CLI for hot changes.
type Server struct {
	addr    string
	mgr     *relay.Manager
	log     *slog.Logger
	handler http.Handler
	srv     *http.Server
	ln      net.Listener
}

func NewServer(addr string, mgr *relay.Manager, logger *slog.Logger) *Server {
	s := &Server{addr: addr, mgr: mgr, log: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /config", s.handleConfig)
	mux.HandleFunc("GET /upstreams", s.handleUpstreams)
	mux.HandleFunc("PUT /upstreams/{name}", s.handlePutUpstream)
	mux.HandleFunc("DELETE /upstreams/{name}", s.handleDeleteUpstream)
	mux.HandleFunc("POST /upstreams/{name}/test", s.handleTestUpstream)
	mux.HandleFunc("POST /reload", s.handleReload)
	mux.HandleFunc("POST /password", s.handlePassword)
	mux.HandleFunc("POST /use", s.handleUse)

	s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		token := s.mgr.Snapshot().Config.AdminToken
		if !relay.AuthenticateBearer(r.Header, token) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		mux.ServeHTTP(w, r)
	})
	s.srv = &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

// Handler returns the API handler. Tests use it with httptest.
func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	s.ln = ln
	go func() {
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("admin API stopped", "error", err)
		}
	}()
	return nil
}

func (s *Server) Addr() string {
	if s.ln != nil {
		return s.ln.Addr().String()
	}
	return s.addr
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.srv.Shutdown(ctx)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.Status())
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.RedactedConfig())
}

func (s *Server) handleUpstreams(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.Status().Upstreams)
}

func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.ReloadFile(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "generation": s.mgr.Status().Generation})
}

func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if err := s.mgr.UpdatePassword(in.Password); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "generation": s.mgr.Status().Generation})
}

func (s *Server) handleUse(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if err := s.mgr.UseUpstream(in.Name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "active_upstream": in.Name, "generation": s.mgr.Status().Generation})
}

type upstreamInput struct {
	Type       string `json:"type"`
	URL        string `json:"url"`
	Address    string `json:"address"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	SkipVerify bool   `json:"skip_verify"`
}

func (s *Server) handlePutUpstream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeError(w, http.StatusBadRequest, "upstream name is required")
		return
	}
	var in upstreamInput
	if !decodeJSON(w, r, &in) {
		return
	}
	up := config.Upstream{
		Type:       in.Type,
		URL:        in.URL,
		Address:    in.Address,
		Username:   in.Username,
		Password:   in.Password,
		SkipVerify: in.SkipVerify,
	}
	if err := s.mgr.UpsertUpstream(name, up); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name, "generation": s.mgr.Status().Generation})
}

func (s *Server) handleDeleteUpstream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.mgr.RemoveUpstream(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": name, "generation": s.mgr.Status().Generation})
}

func (s *Server) handleTestUpstream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var in struct {
		Target         string `json:"target"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Target == "" {
		in.Target = "www.example.com:443"
	}
	timeout := 10 * time.Second
	if in.TimeoutSeconds > 0 && in.TimeoutSeconds <= 120 {
		timeout = time.Duration(in.TimeoutSeconds) * time.Second
	}
	latency, err := s.mgr.TestUpstream(r.Context(), name, in.Target, timeout)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"upstream":   name,
		"target":     in.Target,
		"latency_ms": latency.Milliseconds(),
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, out any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}
