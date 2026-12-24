package main

// Admin API: runtime changes to the daemon's own configuration, behind a bearer
// token. The rest of the API trusts its transport (the tailnet); changing how much
// work a host admits is an operator action, so it also needs the host's admin
// token: --admin-token-file, created (0600, random) under --state-dir on first
// start when absent, so an operator with root on the host can read it and nothing
// secret ever goes into a config or Nix store path.
//
//	GET    /limits          live limits + usage (open, like /status)
//	GET    /admin/limits    same
//	PUT    /admin/limits    {max_concurrent, per_class:{TYPE:N}, replace, reason}
//	DELETE /admin/limits    back to the flag defaults
//	GET    /holds                 operator holds (open, like /status)
//	PUT    /admin/holds/{unit}    {reason}: withhold the unit until removed
//	DELETE /admin/holds/{unit}    remove the hold

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/engine"
)

// loadAdminToken reads the token file, creating it with a fresh random token if
// it does not exist. An empty path disables the admin API (every call is 403).
func loadAdminToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	if b, err := os.ReadFile(path); err == nil {
		tok := strings.TrimSpace(string(b))
		if tok == "" {
			return "", errors.New("admin token file " + path + " is empty")
		}
		return tok, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(raw[:])
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	log.Printf("admin: created admin token %s", path)
	return tok, nil
}

// adminAuth wraps h so it needs "Authorization: Bearer <token>".
func adminAuth(token string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token == "" {
			writeErr(w, http.StatusForbidden, "admin API disabled (no --admin-token-file)")
			return
		}
		got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			log.Printf("admin: rejected %s %s from %s (bad or missing token)", r.Method, r.URL.Path, r.RemoteAddr)
			writeErr(w, http.StatusUnauthorized, "admin token required (Authorization: Bearer …)")
			return
		}
		h(w, r)
	}
}

// adminActor names who made an admin change, for the log and limits.set_by.
func adminActor(r *http.Request) string {
	if a := strings.TrimSpace(r.Header.Get("X-HITL-Actor")); a != "" {
		return a + " (" + r.RemoteAddr + ")"
	}
	return r.RemoteAddr
}

func adminRoutes(ctx context.Context, mux *http.ServeMux, mgr *engine.Manager, token string) {
	get := func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, mgr.Limits()) }
	mux.HandleFunc("GET /limits", get)
	mux.HandleFunc("GET /admin/limits", get)
	mux.HandleFunc("PUT /admin/limits", adminAuth(token, func(w http.ResponseWriter, r *http.Request) {
		var req api.LimitsRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
			return
		}
		l, err := mgr.SetLimits(ctx, req, adminActor(r))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, l)
	}))
	mux.HandleFunc("DELETE /admin/limits", adminAuth(token, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, mgr.ResetLimits(ctx, adminActor(r)))
	}))

	// Operator holds (engine/hold.go): take a unit out of service by hand, with a
	// reason; probes never put it back.
	mux.HandleFunc("GET /holds", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, mgr.Holds()) })
	mux.HandleFunc("PUT /admin/holds/{unit}", adminAuth(token, func(w http.ResponseWriter, r *http.Request) {
		var req api.HoldRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
			return
		}
		h, err := mgr.PlaceHold(ctx, r.PathValue("unit"), req.Reason, adminActor(r))
		if err != nil {
			writeErr(w, holdStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, h)
	}))
	mux.HandleFunc("DELETE /admin/holds/{unit}", adminAuth(token, func(w http.ResponseWriter, r *http.Request) {
		h, err := mgr.RemoveHold(ctx, r.PathValue("unit"), adminActor(r))
		if err != nil {
			writeErr(w, holdStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, h)
	}))
}

func holdStatus(err error) int {
	switch {
	case errors.Is(err, engine.ErrBadHold):
		return http.StatusBadRequest
	case errors.Is(err, engine.ErrUnknownUnit), errors.Is(err, engine.ErrNoHold):
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}
