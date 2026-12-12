// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package web

import (
	"embed"
	"net/http"
)

// Roundtable's icon: a round table with six seats. Apps that show a
// connector's icon (claude.ai, ChatGPT) look for the server's favicon; with
// none, their icon services fell back to the parent domain's (0.5.1).
//
//go:embed static
var static embed.FS

func (s *Server) routeIcons(mux *http.ServeMux) {
	serve := func(path, file, kind string) {
		b, err := static.ReadFile("static/" + file)
		if err != nil {
			panic(err)
		}
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", kind)
			w.Header().Set("Cache-Control", "public, max-age=86400")
			w.Write(b)
		})
	}
	serve("/favicon.ico", "favicon.ico", "image/x-icon")
	serve("/favicon.svg", "icon.svg", "image/svg+xml")
	serve("/icon.svg", "icon.svg", "image/svg+xml")
	serve("/apple-touch-icon.png", "apple-touch-icon.png", "image/png")
	serve("/apple-touch-icon-precomposed.png", "apple-touch-icon.png", "image/png")
}
