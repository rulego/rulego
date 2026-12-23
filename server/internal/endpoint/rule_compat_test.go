package endpoint

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/julienschmidt/httprouter"
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
)

type fakeRuleAdmin struct {
	saved          bool
	baseInfo       types.RuleChainBaseInfo
	baseInfoCalled bool
}

func (f *fakeRuleAdmin) SaveAndLoad(string, string, []byte) error {
	f.saved = true
	return nil
}
func (f *fakeRuleAdmin) Deploy(string, string) error   { return nil }
func (f *fakeRuleAdmin) Undeploy(string, string) error { return nil }
func (f *fakeRuleAdmin) Delete(string, string) error   { return nil }
func (f *fakeRuleAdmin) SaveBaseInfo(_, _ string, info types.RuleChainBaseInfo) error {
	f.baseInfo = info
	f.baseInfoCalled = true
	return nil
}
func (f *fakeRuleAdmin) SaveConfiguration(string, string, string, interface{}) error { return nil }
func (f *fakeRuleAdmin) SetMainChainId(string, string) error                         { return nil }
func (f *fakeRuleAdmin) GetEngine(string, string) (types.RuleEngine, bool)           { return nil, false }
func (f *fakeRuleAdmin) GetRuleConfig(string) types.Config                           { return types.Config{} }
func (f *fakeRuleAdmin) GetSetting(string, string) string                            { return "" }
func (f *fakeRuleAdmin) AddLifecycleListener(services.ChainLifecycleListener)        {}

type fakeChainCatalog struct{}

func (fakeChainCatalog) List(string, string, *bool, *bool, string, int, int) ([]types.RuleChain, int, error) {
	return nil, 0, nil
}
func (fakeChainCatalog) Get(string, string) ([]byte, error) { return nil, os.ErrNotExist }
func (fakeChainCatalog) GetAsRuleChain(string, string) (types.RuleChain, error) {
	return types.RuleChain{}, os.ErrNotExist
}

type allowAuthorizer struct {
	allowed map[string]bool
}

func (a *allowAuthorizer) Authorize(_ *model.UserContext, resource, action string) error {
	if a.allowed[resource+":"+action] {
		return nil
	}
	return errors.New("forbidden")
}

func newRuleCompatHandler(t *testing.T, admin *fakeRuleAdmin, authorizer services.Authorizer) http.Handler {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.RequireAuth = false
	cfg.Users = map[string]string{"admin": "admin,key"}
	cfg.InitUserMap()
	container := app.NewContainer()
	if err := container.Register(services.KeyRuleManager, services.RuleAdminService(admin)); err != nil {
		t.Fatal(err)
	}
	if err := container.Register(services.KeyRuleCatalog, services.ChainCatalog(fakeChainCatalog{})); err != nil {
		t.Fatal(err)
	}
	container.RegisterIfAbsent(services.KeyAuthorizer, authorizer)
	srv := NewServer(container, &cfg, types.DefaultLogger())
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

func TestSaveWithVersionMarkFallsBackWithout500(t *testing.T) {
	admin := &fakeRuleAdmin{}
	handler := newRuleCompatHandler(t, admin, &allowAuthorizer{allowed: map[string]bool{"rule:write": true}})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/rules/demo?versionMark=1", strings.NewReader(`{}`))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("save with versionMark=1 and no version service: code = %d body=%s, want 200", w.Code, w.Body.String())
	}
	if !admin.saved {
		t.Fatal("SaveAndLoad fallback was not called")
	}
}

func TestVersionRoutesAbsentWithoutVersionService(t *testing.T) {
	admin := &fakeRuleAdmin{}
	handler := newRuleCompatHandler(t, admin, &allowAuthorizer{allowed: map[string]bool{"rule:read": true}})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/rules/demo/versions", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("versions route without service: code = %d, want 404", w.Code)
	}
}

func TestSaveBaseInfoForcesDisabledWithoutOperatePermission(t *testing.T) {
	cases := []struct {
		name         string
		allowed      map[string]bool
		body         string
		wantDisabled bool
	}{
		{
			name:         "write only forces disabled",
			allowed:      map[string]bool{"rule:write": true},
			body:         `{"name":"x"}`,
			wantDisabled: true,
		},
		{
			name:         "write+operate keeps legacy deploy intent",
			allowed:      map[string]bool{"rule:write": true, "rule:operate": true},
			body:         `{"name":"x"}`,
			wantDisabled: false,
		},
		{
			name:         "write+operate respects explicit disabled",
			allowed:      map[string]bool{"rule:write": true, "rule:operate": true},
			body:         `{"name":"x","disabled":true}`,
			wantDisabled: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			admin := &fakeRuleAdmin{}
			handler := newRuleCompatHandler(t, admin, &allowAuthorizer{allowed: tc.allowed})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/rules/new/base", strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d body=%s", w.Code, w.Body.String())
			}
			if !admin.baseInfoCalled {
				t.Fatal("SaveBaseInfo not called")
			}
			if admin.baseInfo.Disabled != tc.wantDisabled {
				t.Errorf("baseInfo.Disabled = %v, want %v", admin.baseInfo.Disabled, tc.wantDisabled)
			}
		})
	}
}
