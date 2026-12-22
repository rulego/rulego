package endpoint

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/julienschmidt/httprouter"
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/internal/modules/iotpoint"
	"github.com/rulego/rulego/server/services"
)

func newIoTPointHandler(t *testing.T, withModule bool, authorizer services.Authorizer) http.Handler {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.RequireAuth = false
	cfg.Users = map[string]string{"admin": "admin,key"}
	cfg.InitUserMap()
	container := app.NewContainer()
	logger := types.DefaultLogger()
	if withModule {
		m := iotpoint.New()
		if err := m.Init(&app.ModuleContext{Container: container, Config: &cfg, Logger: logger}); err != nil {
			t.Fatalf("iotpoint Init: %v", err)
		}
	}
	if authorizer != nil {
		container.RegisterIfAbsent(services.KeyAuthorizer, authorizer)
	}
	srv := NewServer(container, &cfg, logger)
	ep, err := srv.NewStandardRestEndpoint()
	if err != nil {
		t.Fatalf("NewStandardRestEndpoint: %v", err)
	}
	router, ok := ep.(interface{ Router() *httprouter.Router })
	if !ok || router.Router() == nil {
		t.Fatal("rest endpoint exposes no http router")
	}
	return router.Router()
}

func TestIoTPointRoutesOnlyRegisteredWithModule(t *testing.T) {
	handler := newIoTPointHandler(t, false, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/iot/point-templates", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("without module: code = %d, want 404", w.Code)
	}
}

func TestIoTPointRoutesUseCompatAuthorization(t *testing.T) {
	auth := &recordingAuthorizer{allow: map[string]bool{"config:read": true}}
	handler := newIoTPointHandler(t, true, auth)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/iot/point-templates", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("legacy authorizer: code = %d body=%s, want 200", w.Code, w.Body.String())
	}
	if len(auth.calls) != 1 || auth.calls[0] != "config:read" {
		t.Fatalf("authorizer calls = %v, want [config:read]", auth.calls)
	}

	denied := newIoTPointHandler(t, true, &recordingAuthorizer{allow: map[string]bool{}})
	req = httptest.NewRequest(http.MethodGet, "/api/v1/iot/point-templates", nil)
	w = httptest.NewRecorder()
	denied.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("denied: code = %d, want 403", w.Code)
	}
}
