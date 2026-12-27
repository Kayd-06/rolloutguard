/*
Copyright 2026 Kunal Dadlani.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package ui serves RolloutGuard's embedded, read-only live web dashboard.
//
// The server only answers GET and HEAD requests, exposes no mutation endpoints, and reads
// exclusively through a controller-runtime client.Reader (normally the manager's cache), so it
// needs no additional RBAC permissions and adds no read load to the Kubernetes API server.
package ui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
)

//go:embed static/*
var staticFS embed.FS

const (
	// DefaultPollInterval is how often each SSE connection re-reads the cached snapshot.
	DefaultPollInterval = 1500 * time.Millisecond
	// DefaultKeepAliveInterval is how often idle SSE connections receive a ": keepalive" comment.
	DefaultKeepAliveInterval = 15 * time.Second
	// DefaultShutdownTimeout bounds graceful HTTP shutdown.
	DefaultShutdownTimeout = 5 * time.Second

	contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
		"connect-src 'self'; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

// Options configures the UI server.
type Options struct {
	// BindAddress is the listen address, for example ":8090".
	BindAddress string
	// PollInterval is the SSE snapshot polling interval. Defaults to DefaultPollInterval.
	PollInterval time.Duration
	// KeepAliveInterval is the SSE heartbeat interval. Defaults to DefaultKeepAliveInterval.
	KeepAliveInterval time.Duration
	// ShutdownTimeout bounds graceful shutdown. Defaults to DefaultShutdownTimeout.
	ShutdownTimeout time.Duration
	// Logger is optional; defaults to the controller-runtime "ui" logger.
	Logger logr.Logger
}

// Server is the read-only dashboard HTTP server. It implements manager.Runnable.
type Server struct {
	reader            client.Reader
	bindAddress       string
	pollInterval      time.Duration
	keepAliveInterval time.Duration
	shutdownTimeout   time.Duration
	log               logr.Logger
	now               func() time.Time

	indexHTML []byte
	appJS     []byte
	styleCSS  []byte
}

// NewServer returns a UI server backed by reader, which should be a cached client.
func NewServer(reader client.Reader, opts Options) (*Server, error) {
	if reader == nil {
		return nil, errors.New("ui: reader must not be nil")
	}
	if strings.TrimSpace(opts.BindAddress) == "" {
		return nil, errors.New("ui: bind address must not be empty")
	}
	s := &Server{
		reader:            reader,
		bindAddress:       opts.BindAddress,
		pollInterval:      opts.PollInterval,
		keepAliveInterval: opts.KeepAliveInterval,
		shutdownTimeout:   opts.ShutdownTimeout,
		log:               opts.Logger,
		now:               time.Now,
	}
	if s.pollInterval <= 0 {
		s.pollInterval = DefaultPollInterval
	}
	if s.keepAliveInterval <= 0 {
		s.keepAliveInterval = DefaultKeepAliveInterval
	}
	if s.shutdownTimeout <= 0 {
		s.shutdownTimeout = DefaultShutdownTimeout
	}
	if s.log.GetSink() == nil {
		s.log = log.Log.WithName("ui")
	}
	var err error
	if s.indexHTML, err = fs.ReadFile(staticFS, "static/index.html"); err != nil {
		return nil, fmt.Errorf("ui: read embedded index: %w", err)
	}
	if s.appJS, err = fs.ReadFile(staticFS, "static/app.js"); err != nil {
		return nil, fmt.Errorf("ui: read embedded script: %w", err)
	}
	if s.styleCSS, err = fs.ReadFile(staticFS, "static/style.css"); err != nil {
		return nil, fmt.Errorf("ui: read embedded stylesheet: %w", err)
	}
	return s, nil
}

// NeedLeaderElection makes the dashboard run on every replica, not only the leader,
// so kubectl port-forward works against any controller Pod.
func (s *Server) NeedLeaderElection() bool { return false }

// Handler returns the HTTP handler with method restrictions and security headers applied.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/{$}", s.handleIndex)
	mux.HandleFunc("/app.js", staticAsset(s.appJS, "text/javascript; charset=utf-8"))
	mux.HandleFunc("/style.css", staticAsset(s.styleCSS, "text/css; charset=utf-8"))
	mux.HandleFunc("/api/healthz", s.handleHealthz)
	mux.HandleFunc("/api/rollouts", s.handleRollouts)
	mux.HandleFunc("/api/rollouts/{namespace}/{name}", s.handleRollout)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONError(w, http.StatusNotFound, "not found")
	})
	return securityHeaders(readOnly(mux))
}

// Start implements manager.Runnable. It serves until ctx is cancelled, then shuts down gracefully.
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.bindAddress)
	if err != nil {
		return fmt.Errorf("ui: listen on %s: %w", s.bindAddress, err)
	}
	return s.serve(ctx, ln)
}

func (s *Server) serve(ctx context.Context, ln net.Listener) error {
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()

	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()
	s.log.Info("serving read-only RolloutGuard dashboard", "address", ln.Addr().String())

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	// Cancelling the base context unblocks SSE handlers so Shutdown does not wait on them.
	cancelBase()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()
	shutdownErr := srv.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		_ = srv.Close()
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if shutdownErr != nil {
		return fmt.Errorf("ui: graceful shutdown: %w", shutdownErr)
	}
	s.log.Info("stopped read-only RolloutGuard dashboard")
	return nil
}

func readOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed: the dashboard is read-only")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func staticAsset(body []byte, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(body)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(s.indexHTML)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleRollouts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	snap, err := s.buildSnapshot(r.Context(), strings.TrimSpace(q.Get("namespace")), strings.TrimSpace(q.Get("phase")))
	if err != nil {
		s.log.Error(err, "unable to list CanaryRollouts for dashboard")
		writeJSONError(w, http.StatusInternalServerError, "unable to list rollouts")
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleRollout(w http.ResponseWriter, r *http.Request) {
	key := types.NamespacedName{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
	var ro rolloutv1beta1.CanaryRollout
	if err := s.reader.Get(r.Context(), key, &ro); err != nil {
		if apierrors.IsNotFound(err) {
			writeJSONError(w, http.StatusNotFound, "rollout not found")
			return
		}
		s.log.Error(err, "unable to get CanaryRollout for dashboard", "rollout", key.String())
		writeJSONError(w, http.StatusInternalServerError, "unable to get rollout")
		return
	}
	writeJSON(w, http.StatusOK, s.buildRolloutView(r.Context(), &ro))
}

// snapshotPayload returns the encoded snapshot and a hash that ignores GeneratedAt.
func (s *Server) snapshotPayload(ctx context.Context) ([]byte, [sha256.Size]byte, error) {
	snap, err := s.buildSnapshot(ctx, "", "")
	if err != nil {
		return nil, [sha256.Size]byte{}, err
	}
	generated := snap.GeneratedAt
	snap.GeneratedAt = time.Time{}
	stable, err := json.Marshal(snap)
	if err != nil {
		return nil, [sha256.Size]byte{}, err
	}
	sum := sha256.Sum256(stable)
	snap.GeneratedAt = generated
	payload, err := json.Marshal(snap)
	if err != nil {
		return nil, [sha256.Size]byte{}, err
	}
	return payload, sum, nil
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	ctx := r.Context()

	payload, lastHash, err := s.snapshotPayload(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.log.Error(err, "unable to build initial dashboard snapshot")
		writeJSONError(w, http.StatusInternalServerError, "unable to list rollouts")
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	writeEvent := func(data []byte) bool {
		if _, err := fmt.Fprintf(w, "event: rollouts\ndata: %s\n\n", data); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if _, err := fmt.Fprint(w, "retry: 3000\n"); err != nil {
		return
	}
	if !writeEvent(payload) {
		return
	}

	poll := time.NewTicker(s.pollInterval)
	defer poll.Stop()
	keepAlive := time.NewTicker(s.keepAliveInterval)
	defer keepAlive.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-keepAlive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-poll.C:
			payload, hash, err := s.snapshotPayload(ctx)
			if err != nil {
				if ctx.Err() == nil {
					s.log.V(1).Info("unable to refresh dashboard snapshot", "error", err.Error())
				}
				continue
			}
			if hash == lastHash {
				continue
			}
			lastHash = hash
			if !writeEvent(payload) {
				return
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "encode response")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
