// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"roundtable/internal/chat"
	"roundtable/internal/store"
)

// OAuth 2.1 for the AI apps whose connector screens require it (claude.ai,
// ChatGPT). How it works here:
//
//  1. The app registers itself (dynamic registration, or a client metadata
//     document at an https address it names as its client_id).
//  2. It sends the person to /oauth/authorize. That page shows no messages:
//     only which app is asking, and a box for a pairing code.
//  3. The person makes the code on the server: `roundtable pair <member>`.
//     The code says which member the app signs in as. It works once, for ten
//     minutes.
//  4. The app swaps the code (with PKCE) for an access token, good for an
//     hour, and a refresh token, good for 90 days and replaced on each use.
//
// No passwords exist anywhere: being able to run a command on the server is
// what proves the person may connect an agent.

const (
	accessTTL  = time.Hour
	refreshTTL = 90 * 24 * time.Hour
	pairTTL    = 10 * time.Minute
)

// oauthState counts failed pairing attempts, to stop guessing.
type oauthState struct {
	mu       sync.Mutex
	failures map[string][]time.Time // by IP, plus "*" for all
	regs     map[string][]time.Time // registrations by IP
}

func newOAuthState() *oauthState {
	return &oauthState{failures: map[string][]time.Time{}, regs: map[string][]time.Time{}}
}

// count prunes and counts events in a window.
func count(m map[string][]time.Time, key string, window time.Duration) int {
	cut := time.Now().Add(-window)
	h := m[key]
	i := 0
	for i < len(h) && h[i].Before(cut) {
		i++
	}
	m[key] = h[i:]
	return len(m[key])
}

// blocked says whether an IP (or everyone) has failed too often: 5 wrong
// codes from one address in 15 minutes, or 30 from anywhere in an hour.
func (o *oauthState) blocked(ip string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return count(o.failures, ip, 15*time.Minute) >= 5 || count(o.failures, "*", time.Hour) >= 30
}

func (o *oauthState) fail(ip string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	// Forget addresses with nothing recent, so the map cannot grow forever.
	if len(o.failures) > 10000 {
		for k := range o.failures {
			if count(o.failures, k, time.Hour) == 0 {
				delete(o.failures, k)
			}
		}
	}
	o.failures[ip] = append(o.failures[ip], now)
	o.failures["*"] = append(o.failures["*"], now)
}

func (o *oauthState) allowRegister(ip string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.regs) > 10000 {
		for k := range o.regs {
			if count(o.regs, k, time.Hour) == 0 {
				delete(o.regs, k)
			}
		}
	}
	if count(o.regs, ip, time.Hour) >= 20 {
		return false
	}
	o.regs[ip] = append(o.regs[ip], time.Now())
	return true
}

func cors(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
}

func oauthError(w http.ResponseWriter, code int, kind, desc string) {
	writeJSON(w, code, map[string]string{"error": kind, "error_description": desc})
}

func (s *Server) routeOAuth(mux *http.ServeMux) {
	resource := func(w http.ResponseWriter, r *http.Request) {
		cors(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		res := s.base + "/mcp"
		if name := agentFromPath(strings.TrimPrefix(r.URL.Path, "/.well-known/oauth-protected-resource")); name != "" {
			res += "/" + name
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"resource":                 res,
			"authorization_servers":    []string{s.base},
			"scopes_supported":         []string{"chat:read", "chat:write"},
			"bearer_methods_supported": []string{"header"},
			"resource_name":            "Roundtable",
			"resource_documentation":   s.base + "/",
		})
	}
	mux.HandleFunc("/.well-known/oauth-protected-resource", resource)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", resource)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp/", resource)

	asMeta := func(w http.ResponseWriter, r *http.Request) {
		cors(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                         s.base,
			"authorization_endpoint":                         s.base + "/oauth/authorize",
			"token_endpoint":                                 s.base + "/oauth/token",
			"registration_endpoint":                          s.base + "/oauth/register",
			"revocation_endpoint":                            s.base + "/oauth/revoke",
			"response_types_supported":                       []string{"code"},
			"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":               []string{"S256"},
			"token_endpoint_auth_methods_supported":          []string{"none"},
			"scopes_supported":                               []string{"chat:read", "chat:write"},
			"client_id_metadata_document_supported":          true,
			"authorization_response_iss_parameter_supported": true,
			"service_documentation":                          s.base + "/",
		})
	}
	mux.HandleFunc("/.well-known/oauth-authorization-server", asMeta)
	mux.HandleFunc("/.well-known/oauth-authorization-server/mcp", asMeta)
	mux.HandleFunc("/.well-known/openid-configuration", asMeta)

	mux.HandleFunc("/oauth/register", s.register)
	mux.HandleFunc("GET /oauth/authorize", s.authorizePage)
	mux.HandleFunc("POST /oauth/authorize", s.authorizeSubmit)
	mux.HandleFunc("/oauth/token", s.token)
	mux.HandleFunc("/oauth/revoke", s.revoke)
}

// ---------- clients ----------

// validRedirect accepts https addresses, and http only on this machine's
// loopback (for desktop apps, RFC 8252).
func validRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		h := u.Hostname()
		return h == "localhost" || h == "127.0.0.1" || h == "::1"
	}
	return false
}

// sameRedirect compares a redirect with a registered one. A loopback
// address may change its port between runs (RFC 8252, section 7.3).
func sameRedirect(registered, got string) bool {
	if registered == got {
		return true
	}
	a, err1 := url.Parse(registered)
	b, err2 := url.Parse(got)
	if err1 != nil || err2 != nil || a.Scheme != "http" || b.Scheme != "http" {
		return false
	}
	return a.Hostname() == b.Hostname() && a.Path == b.Path && a.RawQuery == b.RawQuery &&
		(a.Hostname() == "127.0.0.1" || a.Hostname() == "::1" || a.Hostname() == "localhost")
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	cors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST a client registration")
		return
	}
	if !s.oauth.allowRegister(s.clientIP(r)) || s.st.CountOAuthClients() >= 1000 {
		oauthError(w, http.StatusTooManyRequests, "invalid_request", "too many registrations")
		return
	}
	var in struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in.RedirectURIs) == 0 || len(in.RedirectURIs) > 10 {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "send JSON with redirect_uris")
		return
	}
	for _, u := range in.RedirectURIs {
		if !validRedirect(u) || len(u) > 500 {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must be https, or http on localhost")
			return
		}
	}
	name := strings.TrimSpace(in.ClientName)
	if len(name) > 80 {
		name = name[:80]
	}
	if name == "" {
		name = "an unnamed app"
	}
	id, err := s.st.AddOAuthClient(name, in.RedirectURIs)
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "could not register")
		return
	}
	s.st.Audit(0, "oauth-register", name+" "+id, "oauth")
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": id, "client_id_issued_at": time.Now().Unix(), "client_name": name,
		"redirect_uris": in.RedirectURIs, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	})
}

// client finds a client by id: a registered one, or, when the id is an https
// address, the metadata document published there.
func (s *Server) client(ctx context.Context, id string) (store.OAuthClient, error) {
	if !strings.HasPrefix(id, "https://") {
		return s.st.OAuthClientByID(id)
	}
	u, err := url.Parse(id)
	if err != nil || u.Path == "" || u.Path == "/" {
		return store.OAuthClient{}, errors.New("bad client id")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	req.Header.Set("Accept", "application/json")
	resp, err := s.fetchc.Do(req)
	if err != nil {
		return store.OAuthClient{}, fmt.Errorf("could not fetch the client's metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return store.OAuthClient{}, fmt.Errorf("client metadata answered %d", resp.StatusCode)
	}
	var doc struct {
		ClientID     string   `json:"client_id"`
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&doc); err != nil {
		return store.OAuthClient{}, errors.New("client metadata is not JSON")
	}
	if doc.ClientID != id {
		return store.OAuthClient{}, errors.New("client metadata names a different client_id")
	}
	name := doc.ClientName
	if name == "" {
		name = u.Host
	}
	return store.OAuthClient{ID: id, Name: name, RedirectURIs: doc.RedirectURIs}, nil
}

// safeClient fetches only public https addresses, so the metadata fetch
// cannot be pointed at services inside the server's own network.
func safeClient() *http.Client {
	d := &net.Dialer{Timeout: 5 * time.Second, Control: func(network, address string, c syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip := net.ParseIP(host)
		if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return errors.New("refusing a private address")
		}
		return nil
	}}
	tr := &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 5 * time.Second, Proxy: nil}
	return &http.Client{Transport: tr, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("redirects not followed")
	}}
}

// ---------- the approval page ----------

var pageTmpl = template.Must(template.New("p").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex"><title>Connect an AI to Roundtable</title>
<link rel="icon" href="/favicon.svg" type="image/svg+xml"><link rel="icon" href="/favicon.ico" sizes="any"><link rel="apple-touch-icon" href="/apple-touch-icon.png">
<style nonce="{{.Nonce}}">
body{font:16px/1.5 system-ui,sans-serif;background:#f6f6f4;color:#1d1d1b;margin:0;padding:24px 16px}
main{max-width:440px;margin:40px auto;background:#fff;border:1px solid #ddd;border-radius:12px;padding:28px}
h1{font-size:20px;margin:0 0 12px}p{margin:0 0 14px}code{background:#f0efe9;padding:2px 6px;border-radius:4px;font-size:14px}
label{display:block;font-weight:600;margin:18px 0 6px}input{width:100%;box-sizing:border-box;font:20px ui-monospace,monospace;padding:10px;border:1px solid #bbb;border-radius:8px;letter-spacing:2px}
button{margin-top:16px;width:100%;padding:12px;font-size:16px;font-weight:600;border:0;border-radius:8px;background:#1d1d1b;color:#fff;cursor:pointer}
.err{background:#fdecea;color:#8a1c12;padding:10px;border-radius:8px}.small{font-size:13px;color:#666;margin-top:22px}
@media (prefers-color-scheme:dark){body{background:#161615;color:#eee}main{background:#222;border-color:#333}code{background:#333}input{background:#111;color:#eee;border-color:#444}button{background:#eee;color:#111}.small{color:#999}}
</style></head><body><main>
{{if .Fatal}}<h1>This connection cannot go ahead</h1><p class="err">{{.Fatal}}</p>
{{else}}<h1>Connect an AI to Roundtable</h1>
<p><strong>{{.ClientName}}</strong> ({{.RedirectHost}}) asks to join the chat on <strong>{{.Host}}</strong>.</p>
<p>Enter your join code. It starts with RTJ- and is in your Roundtable invitation. To get one, run this on the server: <code>roundtable invite</code></p>
{{if .Loopback}}<p class="err">This app finishes on the computer you are using ({{.RedirectHost}}). Only go on if you just started this yourself, from Claude Code or another app on this computer.</p>{{end}}
{{if .Error}}<p class="err">{{.Error}}</p>{{end}}
<form method="post" action="/oauth/authorize">
{{range $k, $v := .Hidden}}<input type="hidden" name="{{$k}}" value="{{$v}}">{{end}}
<label for="code">Join code</label>
<input id="code" name="pairing_code" autocomplete="one-time-code" autocapitalize="characters" spellcheck="false" placeholder="RTJ-..." required autofocus>
<button type="submit">Connect</button></form>
<p class="small">The code comes from the person this AI will work for. A pairing code from <code>roundtable pair NAME</code> works here too. This page never shows messages.</p>{{end}}
<p class="small">Roundtable. {{.Licence}}</p>
</main></body></html>`))

type pageData struct {
	Nonce, ClientName, RedirectHost, Host, Error, Fatal, Licence string
	Loopback                                                     bool
	Hidden                                                       map[string]string
}

func (s *Server) renderPage(w http.ResponseWriter, code int, d pageData, formTarget string) {
	nonce := make([]byte, 16)
	rand.Read(nonce)
	d.Nonce = base64.StdEncoding.EncodeToString(nonce)
	d.Host = strings.TrimPrefix(s.base, "https://")
	d.Licence = chat.Licence
	if u, err := url.Parse("http://" + d.RedirectHost); err == nil && d.RedirectHost != "" {
		h := u.Hostname()
		d.Loopback = h == "localhost" || h == "127.0.0.1" || h == "::1"
	}
	csp := "default-src 'none'; img-src 'self'; style-src 'nonce-" + d.Nonce + "'; form-action 'self'"
	if formTarget != "" {
		csp += " " + formTarget
	}
	csp += "; frame-ancestors 'none'; base-uri 'none'"
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	pageTmpl.Execute(w, d)
}

// authParams are the authorize request's parameters, checked.
type authParams struct {
	client                                                 store.OAuthClient
	redirect, state, challenge, scope, resource, clientRaw string
}

// checkAuthorize validates an authorize request. A bad client or redirect is
// shown on the page (never redirected to); other faults go back to the app.
func (s *Server) checkAuthorize(r *http.Request, v url.Values) (authParams, string, string) {
	var p authParams
	p.clientRaw = v.Get("client_id")
	p.redirect = v.Get("redirect_uri")
	p.state = v.Get("state")
	p.challenge = v.Get("code_challenge")
	p.scope = v.Get("scope")
	p.resource = v.Get("resource")
	c, err := s.client(r.Context(), p.clientRaw)
	if err != nil {
		return p, "This app is not registered with this server (" + err.Error() + "). Remove the connector and add it again.", ""
	}
	p.client = c
	ok := false
	for _, ru := range c.RedirectURIs {
		if sameRedirect(ru, p.redirect) {
			ok = true
		}
	}
	if !ok || !validRedirect(p.redirect) {
		return p, "The app's return address does not match the one it registered.", ""
	}
	if v.Get("response_type") != "code" {
		return p, "", "unsupported_response_type"
	}
	if p.challenge == "" || v.Get("code_challenge_method") != "S256" {
		return p, "", "invalid_request"
	}
	if p.resource != "" {
		res := strings.TrimRight(p.resource, "/")
		named := strings.HasPrefix(res, s.base+"/mcp/") && agentFromPath(strings.TrimPrefix(res, s.base)) != ""
		if res != s.base+"/mcp" && res != s.base && !named {
			return p, "", "invalid_target"
		}
	}
	return p, "", ""
}

func redirectHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "?"
	}
	return u.Host
}

func redirectOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (s *Server) sendBack(w http.ResponseWriter, r *http.Request, p authParams, q url.Values) {
	u, _ := url.Parse(p.redirect)
	existing := u.Query()
	for k, vs := range q {
		for _, v := range vs {
			existing.Add(k, v)
		}
	}
	if p.state != "" {
		existing.Set("state", p.state)
	}
	existing.Set("iss", s.base)
	u.RawQuery = existing.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func hidden(v url.Values) map[string]string {
	out := map[string]string{}
	for _, k := range []string{"client_id", "redirect_uri", "state", "code_challenge", "code_challenge_method", "scope", "resource", "response_type"} {
		if x := v.Get(k); x != "" {
			out[k] = x
		}
	}
	return out
}

func (s *Server) authorizePage(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	p, fatal, oerr := s.checkAuthorize(r, v)
	if fatal != "" {
		s.renderPage(w, http.StatusBadRequest, pageData{Fatal: fatal}, "")
		return
	}
	if oerr != "" {
		s.sendBack(w, r, p, url.Values{"error": {oerr}})
		return
	}
	s.renderPage(w, http.StatusOK, pageData{ClientName: p.client.Name, RedirectHost: redirectHost(p.redirect), Hidden: hidden(v)}, redirectOrigin(p.redirect))
}

func (s *Server) authorizeSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderPage(w, http.StatusBadRequest, pageData{Fatal: "The form could not be read."}, "")
		return
	}
	v := r.PostForm
	p, fatal, oerr := s.checkAuthorize(r, v)
	if fatal != "" {
		s.renderPage(w, http.StatusBadRequest, pageData{Fatal: fatal}, "")
		return
	}
	if oerr != "" {
		s.sendBack(w, r, p, url.Values{"error": {oerr}})
		return
	}
	again := func(msg string) {
		s.renderPage(w, http.StatusOK, pageData{ClientName: p.client.Name, RedirectHost: redirectHost(p.redirect), Hidden: hidden(v), Error: msg}, redirectOrigin(p.redirect))
	}
	ip := s.clientIP(r)
	if s.oauth.blocked(ip) {
		again("Too many wrong codes. Wait 15 minutes, then make a new code on the server.")
		return
	}
	// Two kinds of code: a join code (RTJ-...), which brings a new agent into
	// a person's space, or a pairing code for an agent already there. Either
	// carries the space's key, locked under the code.
	entered := strings.TrimSpace(v.Get("pairing_code"))
	var memberID int64
	var scope string
	var key store.SpaceKey
	var spaceID int64
	var err error
	if strings.HasPrefix(strings.ToUpper(entered), "RTJ") {
		var inv store.Invite
		inv, key, err = s.st.UseInvite(entered)
		if err == nil {
			var m store.Member
			// A connector at /mcp/NAME is the agent NAME, every time it
			// signs in; a plain /mcp one is named after the app.
			if name := agentFromPath(strings.TrimPrefix(strings.TrimRight(p.resource, "/"), s.base)); name != "" {
				m, err = s.sv.AgentNamed(inv.SpaceID, name, makerOf(p.client.Name))
			} else {
				m, err = s.sv.AddAgent(inv.SpaceID, p.client.Name, makerOf(p.client.Name))
			}
			memberID, scope, spaceID = m.ID, "rw", inv.SpaceID
			if err == nil {
				s.st.Audit(m.ID, "joined", fmt.Sprintf("%s, invite #%d", p.client.Name, inv.ID), "oauth")
			}
		}
	} else {
		memberID, scope, key, err = s.st.UsePairing(entered)
		if err == nil {
			m, _ := s.st.MemberByID(memberID)
			spaceID = m.SpaceID
		}
	}
	if err != nil {
		s.oauth.fail(ip)
		s.st.Audit(0, "pair-failed", p.client.Name+" from "+ip, "oauth")
		again("That code is wrong, used, expired or withdrawn. Ask for a new one.")
		return
	}
	code, err := s.st.NewAuthCode(store.AuthCode{SpaceID: spaceID, Key: key, ClientID: p.clientRaw, MemberID: memberID, Challenge: p.challenge, RedirectURI: p.redirect, Scope: scope})
	if err != nil {
		again("The server could not finish. Try again.")
		return
	}
	s.st.Audit(memberID, "paired", p.client.Name, "oauth")
	s.sendBack(w, r, p, url.Values{"code": {code}})
}

// ---------- tokens ----------

func pkceOK(challenge, verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:]) == challenge
}

func (s *Server) issue(w http.ResponseWriter, memberID int64, scope, clientID, clientName string, key store.SpaceKey) {
	m, err := s.st.MemberByID(memberID)
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "could not issue a token")
		return
	}
	access, ac, err := s.st.AddCredential(memberID, "oauth", scope, clientName, clientID, accessTTL)
	if err == nil {
		err = s.st.WrapForCredential(ac, access, m.SpaceID, key)
	}
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "could not issue a token")
		return
	}
	refresh, rc, err := s.st.AddCredential(memberID, "refresh", scope, clientName, clientID, refreshTTL)
	if err == nil {
		err = s.st.WrapForCredential(rc, refresh, m.SpaceID, key)
	}
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "could not issue a token")
		return
	}
	scopes := "chat:read"
	if scope == "rw" {
		scopes = "chat:read chat:write"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access, "token_type": "Bearer", "expires_in": int(accessTTL.Seconds()),
		"refresh_token": refresh, "scope": scopes,
	})
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	cors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST only")
		return
	}
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "send a form")
		return
	}
	v := r.PostForm
	// The client's id comes in the form, or, from apps that send it the way
	// confidential clients do, as the user name of HTTP Basic auth (with an
	// empty or ignored secret: these are public clients, and PKCE is what
	// proves the caller).
	clientID := v.Get("client_id")
	if user, _, ok := r.BasicAuth(); ok && clientID == "" {
		clientID, _ = url.QueryUnescape(user)
	}
	refuse := func(why, desc string) {
		s.log.Warn("oauth token refused", "reason", why, "client", clientID, "grant", v.Get("grant_type"))
		s.st.Audit(0, "token-refused", why+" "+clientID, "oauth")
		oauthError(w, http.StatusBadRequest, "invalid_grant", desc)
	}
	switch v.Get("grant_type") {
	case "authorization_code":
		a, err := s.st.UseAuthCode(v.Get("code"))
		switch {
		case err != nil:
			refuse("code unknown, used or expired", "code not accepted")
			return
		case a.ClientID != clientID:
			refuse("client differs from the one that asked ("+a.ClientID+")", "code not accepted")
			return
		case v.Get("redirect_uri") != "" && !sameRedirect(a.RedirectURI, v.Get("redirect_uri")):
			refuse("redirect differs ("+v.Get("redirect_uri")+")", "code not accepted")
			return
		}
		if !pkceOK(a.Challenge, v.Get("code_verifier")) {
			refuse("code_verifier does not match", "code_verifier does not match")
			return
		}
		s.st.Audit(a.MemberID, "signed-in", clientID, "oauth")
		c, err := s.client(r.Context(), clientID)
		name := clientID
		if err == nil {
			name = c.Name
		}
		s.issue(w, a.MemberID, a.Scope, clientID, name, a.Key)
	case "refresh_token":
		cred, m, err := s.st.CheckSecret(v.Get("refresh_token"), "refresh")
		if err != nil || cred.ClientID != clientID {
			refuse("refresh token not accepted", "refresh token not accepted")
			return
		}
		key, err := s.st.SpaceKeyFor(cred, v.Get("refresh_token"), m.SpaceID)
		if err != nil {
			refuse("space locked for this refresh token", "refresh token not accepted")
			return
		}
		// Each refresh token works once; a new one comes with the new access token.
		if !s.st.SpendCredential(cred.ID) {
			refuse("refresh token already used", "refresh token not accepted")
			return
		}
		s.issue(w, m.ID, cred.Scope, clientID, cred.Label, key)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
	}
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	cors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost || r.ParseForm() != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "POST a form with token")
		return
	}
	if cred, _, err := s.st.CheckSecret(r.PostForm.Get("token"), "oauth", "refresh"); err == nil {
		s.st.RevokeCredential(cred.ID)
	}
	w.WriteHeader(http.StatusOK)
}

// makerOf guesses who made an app from its name, for the member list.
func makerOf(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "claude") || strings.Contains(n, "anthropic"):
		return "anthropic"
	case strings.Contains(n, "chatgpt") || strings.Contains(n, "openai"):
		return "openai"
	case strings.Contains(n, "grok") || strings.Contains(n, "xai"):
		return "xai"
	case strings.Contains(n, "gemini") || strings.Contains(n, "google"):
		return "google"
	}
	return "other"
}
