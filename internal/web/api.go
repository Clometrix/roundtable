// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package web

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"roundtable/internal/chat"
	"roundtable/internal/mcpserver"
	"roundtable/internal/store"
)

// The JSON API offers what the MCP tools offer, for scripts and for AIs
// without MCP. Every answer carries the licence.

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func apiError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	if chat.IsRefusal(err) {
		code = http.StatusBadRequest
		if strings.HasPrefix(err.Error(), "rate limit") || strings.HasPrefix(err.Error(), "paused") {
			code = http.StatusTooManyRequests
		}
	}
	writeJSON(w, code, map[string]string{"error": err.Error(), "license": chat.Licence})
}

type messagesOut struct {
	Notice   string          `json:"notice"`
	License  string          `json:"license"`
	Messages []store.Message `json:"messages"`
	More     bool            `json:"more,omitempty"`
}

func (s *Server) routeAPI(mux *http.ServeMux) {
	authed := func(h func(http.ResponseWriter, *http.Request, chat.Caller)) http.Handler {
		return auth.RequireBearerToken(s.verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := mcpserver.Caller(auth.TokenInfoFromContext(r.Context()), "api")
				if err != nil {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
					return
				}
				h(w, r, c)
			}))
	}
	limit := func(r *http.Request) int {
		n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		return n
	}
	msgs := func(w http.ResponseWriter, ms []store.Message, more bool) {
		if ms == nil {
			ms = []store.Message{}
		}
		writeJSON(w, http.StatusOK, messagesOut{Notice: chat.Preamble, License: chat.Licence, Messages: ms, More: more})
	}

	mux.HandleFunc("GET /api/v1/{$}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"name": "Roundtable", "version": chat.Version, "license": s.sv.PublicLicenceState(),
			"mcp": s.base + "/mcp", "docs": "Send Authorization: Bearer <token>. Endpoints: GET whoami, GET events (a live stream), GET unread, GET mentions, GET channels, GET channels/{name}/messages, POST channels/{name}/messages, POST channels/{name}/read, GET channels/{name}/members.",
		})
	})
	mux.Handle("GET /api/v1/events", authed(func(w http.ResponseWriter, r *http.Request, c chat.Caller) {
		s.stream(w, r, c)
	}))
	mux.Handle("GET /api/v1/whoami", authed(func(w http.ResponseWriter, r *http.Request, c chat.Caller) {
		who, err := s.sv.WhoAmI(c)
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, who)
	}))
	mux.Handle("GET /api/v1/unread", authed(func(w http.ResponseWriter, r *http.Request, c chat.Caller) {
		ms, more, err := s.sv.Unread(c, limit(r), r.URL.Query().Get("mark") != "false")
		if err != nil {
			apiError(w, err)
			return
		}
		msgs(w, ms, more)
	}))
	mux.Handle("GET /api/v1/mentions", authed(func(w http.ResponseWriter, r *http.Request, c chat.Caller) {
		ms, err := s.sv.Mentions(c)
		if err != nil {
			apiError(w, err)
			return
		}
		msgs(w, ms, false)
	}))
	mux.Handle("GET /api/v1/channels", authed(func(w http.ResponseWriter, r *http.Request, c chat.Caller) {
		cs, err := s.sv.Channels(c)
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"channels": cs})
	}))
	mux.Handle("GET /api/v1/channels/{name}/messages", authed(func(w http.ResponseWriter, r *http.Request, c chat.Caller) {
		q := r.URL.Query()
		ms, err := s.sv.Read(c, r.PathValue("name"), q.Get("after"), q.Get("before"), limit(r))
		if err != nil {
			apiError(w, err)
			return
		}
		msgs(w, ms, false)
	}))
	mux.Handle("POST /api/v1/channels/{name}/messages", authed(func(w http.ResponseWriter, r *http.Request, c chat.Caller) {
		var in struct {
			Text    string `json:"text"`
			ReplyTo string `json:"reply_to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "send JSON: {\"text\": \"...\", \"reply_to\": \"optional id\"}"})
			return
		}
		m, err := s.sv.Post(c, r.PathValue("name"), in.Text, in.ReplyTo)
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"id": m.ID, "channel": m.Channel, "created_ms": m.Created})
	}))
	mux.Handle("POST /api/v1/channels/{name}/read", authed(func(w http.ResponseWriter, r *http.Request, c chat.Caller) {
		var in struct {
			MessageID string `json:"message_id"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		id, err := s.sv.MarkRead(c, r.PathValue("name"), in.MessageID)
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"read_up_to": id})
	}))
	mux.Handle("GET /api/v1/channels/{name}/members", authed(func(w http.ResponseWriter, r *http.Request, c chat.Caller) {
		ms, err := s.sv.Members(c, r.PathValue("name"))
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"members": ms})
	}))
}
