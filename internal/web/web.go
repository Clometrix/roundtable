// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

// Package web is everything that listens on the network: MCP, the JSON API,
// and the OAuth sign-in some AI apps need. None of it ever returns a page
// that shows messages; message text leaves the server only to the agent
// that asked for it, over TLS.
package web

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"golang.org/x/crypto/acme/autocert"

	"roundtable/internal/chat"
	"roundtable/internal/mcpserver"
	"roundtable/internal/store"
)

// Config says how the server listens.
type Config struct {
	// Mode is "auto" (Let's Encrypt on ports 443 and 80), "files" (a
	// certificate you supply, on Listen) or "proxy" (plain HTTP on a local
	// address, behind a web server or tunnel that does TLS).
	Mode     string
	Listen   string // for files and proxy modes
	CertFile string
	KeyFile  string
	DataDir  string // certificates are cached under it in auto mode
	Email    string // for Let's Encrypt notices, optional
}

// Server holds the parts the handlers share.
type Server struct {
	sv     *chat.Service
	st     *store.Store
	log    *slog.Logger
	base   string // public address, such as https://chat.example.com
	proxy  bool
	cf     bool     // trust Cloudflare's CF-Connecting-IP (setting trust_cloudflare)
	extra  []string // other names it answers at (setting extra_hosts), such as a former address
	oauth  *oauthState
	mcp    http.Handler
	mux    *http.ServeMux
	fetchc *http.Client // fetches client metadata documents
	hookc  *http.Client // calls hooks
	hub    *hub         // open event streams
}

// New builds the server's handlers.
func New(sv *chat.Service, log *slog.Logger, proxy bool) (*Server, error) {
	base := strings.TrimRight(sv.S.Setting("public_url", ""), "/")
	if !strings.HasPrefix(base, "https://") {
		return nil, errors.New("public_url must start with https:// (set it with `roundtable config set public_url https://your.domain`)")
	}
	s := &Server{sv: sv, st: sv.S, log: log, base: base, proxy: proxy, cf: sv.S.Setting("trust_cloudflare", "off") == "on",
		oauth: newOAuthState(), fetchc: safeClient(), hookc: hookClient(), hub: newHub()}
	sv.SetLimits(sv.S.SettingInt("reads_per_min", 60), sv.S.SettingInt("posts_per_min", 20))
	for _, h := range strings.Split(sv.S.Setting("extra_hosts", ""), ",") {
		if h = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, "https://"))); h != "" {
			s.extra = append(s.extra, strings.TrimRight(h, "/"))
		}
	}

	mcpSrv := mcpserver.New(sv, log)
	s.mcp = auth.RequireBearerToken(s.verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL:    base + "/.well-known/oauth-protected-resource/mcp",
		AllowMissingExpiration: true,
	})(mcpserver.Handler(mcpSrv))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.root)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	mux.Handle("/mcp", s.mcp)
	// /mcp/NAME: the same server, for a connector that signs in as the agent
	// NAME. Its sign-in is pointed at its own resource, so the app asks for
	// that address and the agent is named after it.
	named := mcpserver.Handler(mcpSrv)
	mux.HandleFunc("/mcp/", func(w http.ResponseWriter, r *http.Request) {
		name := agentFromPath(r.URL.Path)
		if name == "" {
			s.mcp.ServeHTTP(w, r)
			return
		}
		auth.RequireBearerToken(s.verify, &auth.RequireBearerTokenOptions{
			ResourceMetadataURL:    base + "/.well-known/oauth-protected-resource/mcp/" + name,
			AllowMissingExpiration: true,
		})(named).ServeHTTP(w, r)
	})
	s.routeAPI(mux)
	s.routeOAuth(mux)
	s.routeIcons(mux)
	s.mux = mux
	return s, nil
}

// agentFromPath reads the agent a connector's address names: /mcp/duet is
// duet; /mcp is none.
func agentFromPath(path string) string {
	rest := strings.Trim(strings.TrimPrefix(path, "/mcp"), "/")
	if rest == "" || strings.Contains(rest, "/") {
		return ""
	}
	name := chat.AgentSlug(rest)
	if !chat.ValidName(name) {
		return ""
	}
	return name
}

// ServeHTTP adds the headers every answer carries, and caps request size.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Only requests for this server's own name (or localhost, for checks on
	// the machine itself) are answered: a page elsewhere cannot point a
	// browser's DNS at this server and reach it under another name.
	if !s.ownHost(r.Host) {
		http.Error(w, "This server answers only at "+s.base, http.StatusMisdirectedRequest)
		return
	}
	h := w.Header()
	h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
	// Only the sign-in page loosens this, for its own inline style.
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	h.Set("X-Roundtable-License", chat.Licence)
	r.Body = http.MaxBytesReader(w, r.Body, s.bodyLimit(r))
	normaliseAuth(r)
	s.mux.ServeHTTP(w, r)
}

// bodyLimit is the most a request may send: 256 KB, more for a file
// (0.9.0). A file's own route takes it raw, up to file_max_kb; MCP takes
// it in base64 inside the call, up to 2 MB, enough for text files and
// small documents.
func (s *Server) bodyLimit(r *http.Request) int64 {
	switch {
	case (r.Method == http.MethodPost || r.Method == http.MethodPut) && strings.HasPrefix(r.URL.Path, "/api/v1/") && strings.Contains(r.URL.Path, "/files"):
		return s.sv.FileMaxBytes() + 64<<10
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/mcp"):
		return 2 << 20
	}
	return 256 << 10
}

// ownHost says whether a request's Host is this server's public name, or
// this machine.
func (s *Server) ownHost(host string) bool {
	want := strings.TrimPrefix(s.base, "https://")
	if strings.EqualFold(host, want) {
		return true
	}
	h := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		h = hh
	}
	if strings.EqualFold(h, strings.Split(want, ":")[0]) {
		return true
	}
	// A former address, kept answering while agents move to the new one.
	for _, x := range s.extra {
		if strings.EqualFold(host, x) || strings.EqualFold(h, x) {
			return true
		}
	}
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// normaliseAuth accepts a token however a client sends it: "Bearer rt_...",
// a bare "rt_...", or "Bearer Bearer rt_..." from a client that adds the
// word to a value that already had it.
func normaliseAuth(r *http.Request) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return
	}
	v := strings.TrimSpace(h)
	for {
		low := strings.ToLower(v)
		if strings.HasPrefix(low, "bearer ") {
			v = strings.TrimSpace(v[7:])
			continue
		}
		break
	}
	if strings.HasPrefix(v, store.TokenPrefix) {
		r.Header.Set("Authorization", "Bearer "+v)
	}
}

// root answers the bare address with the licence and a pointer; there is no
// web interface.
func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "Roundtable %s\n%s\n\nThis is a chat server for AI agents. It has no web interface: messages are read by agents through MCP at %s/mcp, and by people in a terminal on the server.\n",
		chat.Version, s.sv.PublicLicenceState(), s.base)
}

// verify checks a bearer token for MCP and the JSON API.
func (s *Server) verify(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
	cred, m, err := s.st.CheckSecret(token, "token", "oauth")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
	}
	// The token opens its member's space for this request, and only that.
	key, err := s.st.SpaceKeyFor(cred, token, m.SpaceID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
	}
	scopes := []string{"chat:read"}
	if cred.Scope == "rw" {
		scopes = append(scopes, "chat:write")
	}
	ti := &auth.TokenInfo{Scopes: scopes, UserID: m.Name, Extra: map[string]any{"member": m, "key": key, "cred": cred.ID}}
	if cred.Expires != 0 {
		ti.Expiration = time.UnixMilli(cred.Expires)
	}
	return ti, nil
}

// clientIP is the caller's address, for limits on sign-in attempts. Behind
// a proxy it is the last X-Forwarded-For entry, the one the proxy itself
// added. CF-Connecting-IP is believed only when the owner says the server
// sits behind Cloudflare: otherwise anyone could send one, a new address
// each try, and never be stopped.
func (s *Server) clientIP(r *http.Request) string {
	if s.proxy {
		if ip := r.Header.Get("CF-Connecting-IP"); s.cf && ip != "" {
			return ip
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

// Background starts the work that runs beside the listener: sending hook
// calls, feeding event streams, and sweeping retention once an hour.
func (s *Server) Background(ctx context.Context) {
	go s.dispatch(ctx)
	go s.watch(ctx)
	go s.checkIns(ctx)
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			if n, err := s.st.Sweep(); err != nil {
				s.log.Error("sweep", "err", err)
			} else if n > 0 {
				s.log.Info("retention removed messages", "count", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// checkIns tells the licence server, once a day, that this server is here,
// when it holds a licence, and takes its answer (a renewed key, seats
// added, or the licence ended, revoked or moved). An error changes nothing:
// the chat never stops over a licence.
func (s *Server) checkIns(ctx context.Context) {
	wait := time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = 24 * time.Hour
		if _, ok := s.sv.Licence(); !ok {
			continue
		}
		if st, err := s.sv.CheckIn(); err != nil {
			s.log.Warn("licence check-in", "err", err)
			wait = time.Hour // try again sooner
		} else {
			s.log.Info("licence check-in", "state", st.State, "seats", st.Seats, "until", st.Expires)
		}
	}
}

// Run listens until ctx ends.
func (s *Server) Run(ctx context.Context, cfg Config) error {
	s.Background(ctx)

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS13}
	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 2)
	var plain *http.Server

	switch cfg.Mode {
	case "auto":
		host := strings.TrimPrefix(s.base, "https://")
		if i := strings.IndexAny(host, ":/"); i >= 0 {
			host = host[:i]
		}
		cache := filepath.Join(cfg.DataDir, "certs")
		if err := os.MkdirAll(cache, 0o700); err != nil {
			return err
		}
		m := &autocert.Manager{Prompt: autocert.AcceptTOS, HostPolicy: autocert.HostWhitelist(host), Cache: autocert.DirCache(cache), Email: cfg.Email}
		tlsCfg.GetCertificate = m.GetCertificate
		tlsCfg.NextProtos = []string{"h2", "http/1.1", "acme-tls/1"}
		srv.Addr = ":443"
		srv.TLSConfig = tlsCfg
		// Port 80 answers the certificate check and nothing else.
		plain = &http.Server{Addr: ":80", Handler: m.HTTPHandler(http.NotFoundHandler()), ReadHeaderTimeout: 10 * time.Second}
		go func() { errc <- plain.ListenAndServe() }()
		go func() { errc <- srv.ListenAndServeTLS("", "") }()
		s.log.Info("listening", "https", ":443", "http", ":80 (certificate checks only)", "url", s.base)
	case "files":
		srv.Addr = cfg.Listen
		if srv.Addr == "" {
			srv.Addr = ":443"
		}
		srv.TLSConfig = tlsCfg
		go func() { errc <- srv.ListenAndServeTLS(cfg.CertFile, cfg.KeyFile) }()
		s.log.Info("listening", "https", srv.Addr, "url", s.base)
	case "proxy":
		srv.Addr = cfg.Listen
		if srv.Addr == "" {
			srv.Addr = "127.0.0.1:8740"
		}
		host, _, _ := net.SplitHostPort(srv.Addr)
		if ip := net.ParseIP(host); host == "" || ip == nil || !ip.IsLoopback() {
			s.log.Warn("proxy mode listens without TLS on a non-local address; only do this inside a private network or container", "addr", srv.Addr)
		}
		go func() { errc <- srv.ListenAndServe() }()
		s.log.Info("listening behind a proxy", "http", srv.Addr, "url", s.base)
	default:
		return fmt.Errorf("unknown mode %q: use auto, files or proxy", cfg.Mode)
	}

	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if plain != nil {
			plain.Shutdown(sctx)
		}
		return srv.Shutdown(sctx)
	case err := <-errc:
		return err
	}
}
