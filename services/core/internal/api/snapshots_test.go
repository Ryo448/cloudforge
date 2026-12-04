package api

import (
	"cloudforge/core/internal/databases"
	"cloudforge/core/internal/persistence"
	"cloudforge/core/internal/snapshots"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestSnapshotR2AndProviderAPIRoutes(t *testing.T) {
	s := fixture(t)
	if err := s.Auth.Bootstrap("admin", "fixture-long-password"); err != nil {
		t.Fatal(err)
	}
	store := s.Store.(*persistence.Store)
	s.Databases = databases.New(store, s.Key)
	svc, err := snapshots.New(t.Context(), store, s.Databases, "test-inst", s.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	s.Snapshots = svc

	admin, err := store.Admin()
	if err != nil {
		t.Fatal(err)
	}
	const dbID = "0123456789abcdef0123456789abcdef"
	view, _ := json.Marshal(map[string]any{"View": databases.Instance{ID: dbID, Name: "App DB", Engine: "postgresql"}})
	if _, err := store.DB.Exec("INSERT INTO hosted_databases(id,owner,engine,data) VALUES(?,?,?,?)", dbID, admin.ID, "postgresql", string(view)); err != nil {
		t.Fatal(err)
	}

	// Verify GET /api/snapshots/r2 works locally and is never exposed on public API.
	w := invoke(s, true, http.MethodGet, "/api/snapshots/r2", "", "", "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"configured":false`) {
		t.Fatalf("GET /api/snapshots/r2: %d %s", w.Code, w.Body.String())
	}
	pub := invoke(s, false, http.MethodGet, "/api/snapshots/r2", "", "", "", nil)
	if pub.Code != http.StatusNotFound && pub.Code != http.StatusUnauthorized {
		t.Fatalf("public R2 route exposed: %d", pub.Code)
	}

	// Default database snapshot status keeps Google Drive as provider.
	w = invoke(s, true, http.MethodGet, "/api/databases/"+dbID+"/snapshots/status", "", "", "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"provider":"google_drive"`) {
		t.Fatalf("GET snapshot status: %d %s", w.Code, w.Body.String())
	}

	// Switching to R2 before configuring or using an invalid provider must fail with 400.
	w = invoke(s, true, http.MethodPut, "/api/databases/"+dbID+"/snapshots/provider", `{"provider":"cloudflare_r2"}`, "", "", nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unconfigured R2 provider, got %d %s", w.Code, w.Body.String())
	}
	w = invoke(s, true, http.MethodPut, "/api/databases/"+dbID+"/snapshots/provider", `{"provider":"unknown"}`, "", "", nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid provider, got %d %s", w.Code, w.Body.String())
	}
	w = invoke(s, true, http.MethodPut, "/api/databases/"+dbID+"/snapshots/provider", `{"provider":"google_drive"}`, "", "", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for google_drive provider, got %d %s", w.Code, w.Body.String())
	}

	// Invalid R2 test payload returns 400 and never echoes secrets.
	secret := "SUPER_SECRET_R2_TOKEN"
	body := `{"accountId":"acc123","accessKeyId":"AKIA123","secretAccessKey":"` + secret + `","bucket":"my-bucket","endpoint":"http://insecure.example.com"}`
	w = invoke(s, true, http.MethodPost, "/api/snapshots/r2/test", body, "", "", nil)
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), secret) {
		t.Fatalf("POST /api/snapshots/r2/test: %d %s", w.Code, w.Body.String())
	}

	// Unconfirmed delete must be rejected.
	w = invoke(s, true, http.MethodPost, "/api/databases/"+dbID+"/snapshots/delete", `{"provider":"google_drive","remoteId":"abc","confirm":false}`, "", "", nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unconfirmed delete, got %d %s", w.Code, w.Body.String())
	}
}
