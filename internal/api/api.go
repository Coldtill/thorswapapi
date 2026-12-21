// Package api exposes the swap service over HTTP using 1Click's routes and
// JSON shapes.
package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/coldtill/thorswapapi/internal/swap"
)

const (
	maxBodyBytes = 64 << 10
	readTimeout  = 15 * time.Second
	// Issuing a quote waits for a THORChain block, possibly more than once.
	quoteTimeout = 4 * time.Minute
)

// Server is the HTTP front end.
type Server struct {
	svc     *swap.Service
	log     *slog.Logger
	keys    [][32]byte
	handler http.Handler
}

// New builds the HTTP handler. With no API keys configured every route is open.
func New(svc *swap.Service, apiKeys []string, log *slog.Logger) *Server {
	s := &Server{svc: svc, log: log}
	for _, k := range apiKeys {
		s.keys = append(s.keys, sha256.Sum256([]byte(k)))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/tokens", s.tokens)
	mux.Handle("POST /v0/quote", s.auth(http.HandlerFunc(s.quote)))
	mux.Handle("GET /v0/status", s.auth(http.HandlerFunc(s.status)))
	mux.Handle("POST /v0/deposit/submit", s.auth(http.HandlerFunc(s.submit)))
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, http.StatusNotFound, "Cannot "+r.Method+" "+r.URL.Path)
	})
	s.handler = s.middleware(mux)
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if p := recover(); p != nil {
				s.log.Error("panic in handler", "path", r.URL.Path, "panic", p)
				writeError(rec, r, http.StatusInternalServerError, "Internal server error")
			}
			if r.URL.Path != "/healthz" && r.URL.Path != "/health" {
				s.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status, "ms", time.Since(start).Milliseconds())
			}
		}()
		r.Body = http.MaxBytesReader(rec, r.Body, maxBodyBytes)
		next.ServeHTTP(rec, r)
	})
}

// auth accepts the same credentials 1Click does: an X-API-Key header or an
// Authorization: Bearer token.
func (s *Server) auth(next http.Handler) http.Handler {
	if len(s.keys) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-API-Key")
		if key == "" {
			if scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
				key = strings.TrimSpace(token)
			}
		}
		sum := sha256.Sum256([]byte(key))
		ok := 0
		for i := range s.keys {
			ok |= subtle.ConstantTimeCompare(sum[:], s.keys[i][:])
		}
		if key == "" || ok != 1 {
			writeError(w, r, http.StatusUnauthorized, "Unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError uses the error envelope 1Click returns; its documented
// BadRequestResponse only requires "message".
func writeError(w http.ResponseWriter, r *http.Request, status int, message string) {
	writeJSON(w, status, map[string]any{
		"message":    message,
		"error":      http.StatusText(status),
		"statusCode": status,
		"timestamp":  time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"path":       r.URL.Path,
	})
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var e *swap.Error
	if errors.As(err, &e) {
		writeError(w, r, e.Status, e.Message)
		return
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, r, http.StatusRequestEntityTooLarge, "Request body too large")
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeError(w, r, http.StatusGatewayTimeout, "Timed out")
		return
	}
	s.log.Error("request failed", "path", r.URL.Path, "error", err)
	writeError(w, r, http.StatusInternalServerError, "Internal server error")
}

func (s *Server) tokens(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	tokens, err := s.svc.Tokens(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, tokens)
}

func (s *Server) quote(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// A quote that reserved a reference must be stored even if the client
	// hangs up, so the work is not tied to the request's cancellation.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), quoteTimeout)
	defer cancel()
	resp, err := s.svc.Quote(ctx, body)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	q := r.URL.Query()
	resp, err := s.svc.Status(ctx, swap.Lookup{
		DepositAddress: q.Get("depositAddress"),
		DepositMemo:    q.Get("depositMemo"),
		CorrelationID:  q.Get("correlationId"),
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TxHash         string `json:"txHash"`
		DepositAddress string `json:"depositAddress"`
		Memo           string `json:"memo"`
		CorrelationID  string `json:"correlationId"`
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "request body is not valid JSON")
		return
	}
	if req.TxHash == "" || (req.DepositAddress == "" && req.CorrelationID == "") {
		writeError(w, r, http.StatusBadRequest, "txHash and depositAddress are required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*readTimeout)
	defer cancel()
	resp, err := s.svc.SubmitDeposit(ctx, swap.Lookup{
		DepositAddress: req.DepositAddress, DepositMemo: req.Memo, CorrelationID: req.CorrelationID,
	}, req.TxHash)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	h := s.svc.Health(ctx)
	status := http.StatusOK
	if !h.OK {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, h)
}
