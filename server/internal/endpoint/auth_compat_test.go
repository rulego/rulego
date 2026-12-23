package endpoint

import (
	"errors"
	"testing"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
)

type recordingAuthorizer struct {
	allow map[string]bool
	calls []string
}

func (a *recordingAuthorizer) Authorize(_ *model.UserContext, resource, action string) error {
	key := resource + ":" + action
	a.calls = append(a.calls, key)
	if a.allow[key] {
		return nil
	}
	return errors.New("denied")
}

type resourceAwareAuthorizer struct {
	*recordingAuthorizer
	supported map[string]bool
}

func (a *resourceAwareAuthorizer) SupportsResource(resource string) bool {
	return a.supported[resource]
}

func newCompatServer(authorizer services.Authorizer) *Server {
	container := app.NewContainer()
	_ = container.Register(services.KeyAuthorizer, authorizer)
	return &Server{
		container: container,
		config: &config.Config{
			RequireAuth:     false,
			DefaultUsername: "admin",
			JwtSecretKey:    "unit-test-secret",
		},
	}
}

func TestAuthWithPermissionCompat_FallsBackToLegacyResource(t *testing.T) {
	cases := []struct {
		name      string
		authorize services.Authorizer
		allowKey  string
		wantCall  string
		wantPass  bool
	}{
		{
			name:      "legacy authorizer uses config",
			authorize: &recordingAuthorizer{allow: map[string]bool{"config:read": true}},
			wantCall:  "config:read",
			wantPass:  true,
		},
		{
			name: "aware authorizer without iot falls back",
			authorize: &resourceAwareAuthorizer{
				recordingAuthorizer: &recordingAuthorizer{allow: map[string]bool{"config:read": true}},
				supported:           map[string]bool{},
			},
			wantCall: "config:read",
			wantPass: true,
		},
		{
			name: "aware authorizer with iot uses new resource",
			authorize: &resourceAwareAuthorizer{
				recordingAuthorizer: &recordingAuthorizer{allow: map[string]bool{"iot:read": true}},
				supported:           map[string]bool{"iot": true},
			},
			wantCall: "iot:read",
			wantPass: true,
		},
		{
			name: "aware authorizer iot deny is not retried with legacy",
			authorize: &resourceAwareAuthorizer{
				recordingAuthorizer: &recordingAuthorizer{allow: map[string]bool{"config:read": true}},
				supported:           map[string]bool{"iot": true},
			},
			wantCall: "iot:read",
			wantPass: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newCompatServer(tc.authorize)
			exchange := newTestExchange(t)
			got := srv.authWithPermissionCompat("iot", "read", "config", "read")(nil, exchange)
			if got != tc.wantPass {
				t.Fatalf("pass = %v, want %v (status=%d)", got, tc.wantPass, outStatus(exchange))
			}
			var rec *recordingAuthorizer
			switch a := tc.authorize.(type) {
			case *recordingAuthorizer:
				rec = a
			case *resourceAwareAuthorizer:
				rec = a.recordingAuthorizer
			}
			if len(rec.calls) != 1 || rec.calls[0] != tc.wantCall {
				t.Fatalf("calls = %v, want [%s]", rec.calls, tc.wantCall)
			}
		})
	}
}

func TestAuthWithRuleWrite_RecordsOperatePermission(t *testing.T) {
	for _, tc := range []struct {
		allowOperate bool
		want         string
	}{
		{allowOperate: true, want: "1"},
		{allowOperate: false, want: "0"},
	} {
		auth := &recordingAuthorizer{allow: map[string]bool{
			"rule:write":   true,
			"rule:operate": tc.allowOperate,
		}}
		srv := newCompatServer(auth)
		exchange := newTestExchange(t)
		if !srv.authWithRuleWrite()(nil, exchange) {
			t.Fatal("rule:write should pass")
		}
		if got := metadataValue(exchange, ruleOperateMetaKey); got != tc.want {
			t.Errorf("ruleOperateMetaKey = %q, want %q", got, tc.want)
		}
	}
}

type stubAuth struct{}

func (stubAuth) Authenticate(string) (*model.UserContext, error) {
	return &model.UserContext{Username: "tenant-1", Attrs: map[string]string{"userId": "user-1"}}, nil
}

func TestChatLimiterKeyFromAuthenticator(t *testing.T) {
	container := app.NewContainer()
	_ = container.Register(services.KeyAuthenticator, services.Authenticator(stubAuth{}))
	_ = container.Register(services.KeyChatLimiterKey, services.ChatLimiterKeyFunc(func(user *model.UserContext) string {
		if user != nil {
			return user.Attrs["userId"]
		}
		return ""
	}))
	cfg := config.DefaultConfig()
	cfg.RequireAuth = true
	srv := NewServer(container, &cfg, types.DefaultLogger())
	exchange := newTestExchange(t)
	exchange.In.Headers().Set("Authorization", "Bearer token")
	if !srv.authWithPermission(services.ResourceRule, "execute")(nil, exchange) {
		t.Fatalf("auth should pass, status=%d", outStatus(exchange))
	}
	if got := metadataValue(exchange, chatLimiterKeyMetaKey); got != "user-1" {
		t.Fatalf("chat limiter key = %q, want user-1", got)
	}
	if got := chatLimiterKeyOf(exchange); got != "user-1" {
		t.Fatalf("chatLimiterKeyOf = %q, want user-1", got)
	}

	plain := newTestExchange(t)
	plain.In.GetMsg().Metadata.PutValue("username", "tenant-1")
	if got := chatLimiterKeyOf(plain); got != "tenant-1" {
		t.Fatalf("fallback key = %q, want tenant-1", got)
	}
}
