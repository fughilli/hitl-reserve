package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/identity"
	"github.com/fughilli/hitl-reserve/runner"
	"github.com/fughilli/hitl-reserve/shared"
)

func doReq(t *testing.T, method, url, token, body string) (*http.Response, api.Limits) {
	t.Helper()
	rq, _ := http.NewRequest(method, url, strings.NewReader(body))
	if token != "" {
		rq.Header.Set("Authorization", "Bearer "+token)
	}
	rq.Header.Set("X-HITL-Actor", "tester")
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var l api.Limits
	_ = json.NewDecoder(resp.Body).Decode(&l)
	return resp, l
}

func TestAdminLimitsAuthAndApply(t *testing.T) {
	dir := t.TempDir()
	tok, err := loadAdminToken(filepath.Join(dir, "admin-token"))
	if err != nil || len(tok) < 32 {
		t.Fatalf("token: %q %v", tok, err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "admin-token")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode %v", fi.Mode())
	}
	if again, _ := loadAdminToken(filepath.Join(dir, "admin-token")); again != tok {
		t.Fatal("token must be stable across restarts")
	}
	mgr := engine.New("rig", time.Hour, noopRunner{}, engine.WithStateDir(dir), engine.WithMaxConcurrent(1),
		engine.WithUnits([]runner.Unit{{Name: "a", Type: "esp32c6"}, {Name: "b", Type: "esp32c6"}}))
	srv := httptest.NewServer(routes(context.Background(), mgr, shared.NewRegistry(), "ws", identity.New(identity.ModeNone), nil, tok, nil))
	defer srv.Close()
	reserveHTTP(t, srv.URL, "x", "")
	q := reserveHTTP(t, srv.URL, "y", "")
	if q.State != api.StateQueued {
		t.Fatal("setup: cap 1 should queue y")
	}

	body := `{"max_concurrent":2,"per_class":{"esp32c6":2},"reason":"scale up"}`
	if r, _ := doReq(t, "PUT", srv.URL+"/admin/limits", "", body); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d", r.StatusCode)
	}
	if r, _ := doReq(t, "PUT", srv.URL+"/admin/limits", "wrong", body); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", r.StatusCode)
	}
	if r, _ := doReq(t, "PUT", srv.URL+"/admin/limits", tok, `{"max_concurrent":2,"bogus":1}`); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", r.StatusCode)
	}
	r, l := doReq(t, "PUT", srv.URL+"/admin/limits", tok, body)
	if r.StatusCode != http.StatusOK || l.MaxConcurrent != 2 || l.Usage.ActiveUnits != 2 || !strings.HasPrefix(l.SetBy, "tester") {
		t.Fatalf("put: %d %+v", r.StatusCode, l)
	}
	if g, _ := mgr.Get(q.ID); g.State != api.StateActive {
		t.Fatal("scale-up must admit the waiter at once")
	}
	if _, l := doReq(t, "GET", srv.URL+"/limits", "", ""); l.MaxConcurrent != 2 || l.Source != api.LimitsSourceAdmin {
		t.Fatalf("get: %+v", l)
	}
	if r, l := doReq(t, "DELETE", srv.URL+"/admin/limits", tok, ""); r.StatusCode != 200 || l.MaxConcurrent != 1 || l.Source != api.LimitsSourceFlags {
		t.Fatalf("delete: %d %+v", r.StatusCode, l)
	}

	// No token configured: the admin API is closed.
	srv2 := httptest.NewServer(routes(context.Background(), mgr, shared.NewRegistry(), "ws", identity.New(identity.ModeNone), nil, "", nil))
	defer srv2.Close()
	if r, _ := doReq(t, "PUT", srv2.URL+"/admin/limits", "anything", body); r.StatusCode != http.StatusForbidden {
		t.Fatalf("disabled admin: %d", r.StatusCode)
	}
}
