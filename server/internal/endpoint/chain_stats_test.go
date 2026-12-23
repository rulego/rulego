package endpoint

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/julienschmidt/httprouter"
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/services"
)

type statsCatalog struct {
	stats     services.ChainStats
	listCalls int
}

func (c *statsCatalog) List(string, string, *bool, *bool, string, int, int) ([]types.RuleChain, int, error) {
	c.listCalls++
	return nil, 0, nil
}
func (c *statsCatalog) Get(string, string) ([]byte, error) { return nil, os.ErrNotExist }
func (c *statsCatalog) GetAsRuleChain(string, string) (types.RuleChain, error) {
	return types.RuleChain{}, os.ErrNotExist
}
func (c *statsCatalog) ChainStats(string) (services.ChainStats, error) {
	return c.stats, nil
}

type plainCatalog struct {
	chains    []types.RuleChain
	listCalls int
}

func (c *plainCatalog) List(string, string, *bool, *bool, string, int, int) ([]types.RuleChain, int, error) {
	c.listCalls++
	return c.chains, len(c.chains), nil
}
func (c *plainCatalog) Get(string, string) ([]byte, error) { return nil, os.ErrNotExist }
func (c *plainCatalog) GetAsRuleChain(string, string) (types.RuleChain, error) {
	return types.RuleChain{}, os.ErrNotExist
}

func newCatalogHandler(t *testing.T, catalog services.ChainCatalog) http.Handler {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.RequireAuth = false
	cfg.DefaultUsername = "admin"
	cfg.Users = map[string]string{"admin": "admin,key"}
	cfg.InitUserMap()
	container := app.NewContainer()
	if err := container.Register(services.KeyRuleCatalog, catalog); err != nil {
		t.Fatal(err)
	}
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

func TestCategoryAndOverviewUseChainStats(t *testing.T) {
	catalog := &statsCatalog{stats: services.ChainStats{
		Total:    3,
		Deployed: 2,
		Disabled: 1,
		Root:     1,
		Sub:      2,
		Categories: map[string]int{
			"ops":   2,
			"meter": 1,
		},
	}}
	handler := newCatalogHandler(t, catalog)

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/category/rule", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("category code = %d body=%s", w.Code, w.Body.String())
	}
	var categoryResp struct {
		Items  []string       `json:"items"`
		Total  int            `json:"total"`
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &categoryResp); err != nil {
		t.Fatal(err)
	}
	if categoryResp.Total != 2 || len(categoryResp.Items) != 2 || categoryResp.Items[0] != "meter" ||
		categoryResp.Counts["ops"] != 2 || categoryResp.Counts["meter"] != 1 {
		t.Errorf("category response = %+v", categoryResp)
	}

	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("overview code = %d body=%s", w.Code, w.Body.String())
	}
	var overviewResp struct {
		Chains struct {
			Total    int `json:"total"`
			Deployed int `json:"deployed"`
			Disabled int `json:"disabled"`
			Root     int `json:"root"`
			Sub      int `json:"sub"`
		} `json:"chains"`
		Categories []string `json:"categories"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &overviewResp); err != nil {
		t.Fatal(err)
	}
	if overviewResp.Chains.Total != 3 || overviewResp.Chains.Deployed != 2 || overviewResp.Chains.Disabled != 1 ||
		overviewResp.Chains.Root != 1 || overviewResp.Chains.Sub != 2 ||
		len(overviewResp.Categories) != 2 || overviewResp.Categories[0] != "meter" {
		t.Errorf("overview response = %+v", overviewResp)
	}
	if catalog.listCalls != 0 {
		t.Errorf("List called %d times, want 0 when ChainStatsProvider is implemented", catalog.listCalls)
	}
}

func TestCategoryAndOverviewFallbackToList(t *testing.T) {
	chain := func(id, category string, root, disabled bool) types.RuleChain {
		var c types.RuleChain
		c.RuleChain.ID = id
		c.RuleChain.Root = root
		c.RuleChain.Disabled = disabled
		c.RuleChain.AdditionalInfo = map[string]interface{}{"category": category}
		return c
	}
	catalog := &plainCatalog{chains: []types.RuleChain{
		chain("a", "ops", true, false),
		chain("b", "ops", false, true),
	}}
	handler := newCatalogHandler(t, catalog)

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/category/rule", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("category code = %d body=%s", w.Code, w.Body.String())
	}
	var categoryResp struct {
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &categoryResp); err != nil {
		t.Fatal(err)
	}
	if categoryResp.Counts["ops"] != 2 {
		t.Errorf("category counts = %v, want ops=2", categoryResp.Counts)
	}

	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("overview code = %d body=%s", w.Code, w.Body.String())
	}
	if catalog.listCalls != 2 {
		t.Errorf("List called %d times, want 2 (fallback per endpoint)", catalog.listCalls)
	}
}
