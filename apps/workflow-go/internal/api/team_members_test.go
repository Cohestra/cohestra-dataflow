package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dataflow-poc/workflow-go/internal/model"
	"github.com/google/uuid"
)

func TestControlTeamMemberRemovalAndRoleChange(t *testing.T) {
	f := newControlFixture(t)
	other := newControlFixture(t)
	ctx := context.Background()
	exec := func(sql string, args ...interface{}) {
		t.Helper()
		if _, err := f.db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE users SET role='owner' WHERE id=$1`, f.user)
	second := uuid.NewString()
	exec(`INSERT INTO users(id,tenant_id,email,role,email_verified) VALUES($1,$2,$3,'member',true)`, second, f.tenant, second+"@fixture.invalid")
	refreshTokens := func(user string) int {
		t.Helper()
		var live int
		if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM refresh_tokens WHERE user_id=$1 AND revoked_at IS NULL`, user).Scan(&live); err != nil {
			t.Fatal(err)
		}
		return live
	}
	s := &Server{DB: f.app}
	mux := http.NewServeMux()
	s.registerTeam(mux)
	owner := model.TenantContext{TenantID: f.tenant, UserID: f.user, Role: "owner"}
	call := func(actor model.TenantContext, method, user, body string, want int) {
		t.Helper()
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, withTenant(httptest.NewRequest(method, "/api/team/members/"+user, strings.NewReader(body)), actor))
		if response.Code != want {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, user, response.Code, want, response.Body.String())
		}
	}

	// Only owners may change members, and only in their own workspace.
	call(model.TenantContext{TenantID: f.tenant, UserID: second, Role: "member"}, http.MethodDelete, f.user, "", 403)
	call(model.TenantContext{TenantID: other.tenant, UserID: other.user, Role: "owner"}, http.MethodDelete, second, "", 404)
	call(owner, http.MethodDelete, "not-a-uuid", "", 404)
	call(owner, http.MethodPatch, second, `{"role":"admin"}`, 400)

	// The last owner can be neither removed nor demoted.
	call(owner, http.MethodDelete, f.user, "", 409)
	call(owner, http.MethodPatch, f.user, `{"role":"member"}`, 409)

	// Promoting signs the member out so the new role takes effect.
	if _, err := s.issueRefreshToken(ctx, second); err != nil {
		t.Fatal(err)
	}
	call(owner, http.MethodPatch, second, `{"role":"owner"}`, 200)
	if live := refreshTokens(second); live != 0 {
		t.Fatalf("%d sessions survived the role change", live)
	}

	// Demoting caps the member's API tokens at the new role.
	token := randomToken()
	exec(`INSERT INTO api_tokens(tenant_id,name,token_hash,role,created_by) VALUES($1,'fixture',$2,'owner',$3)`, f.tenant, sha256Hex(token), second)
	authenticate := func() (model.TenantContext, error) {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		return s.authenticate(request)
	}
	if actor, err := authenticate(); err != nil || actor.Role != "owner" {
		t.Fatalf("token before demotion: role=%q err=%v", actor.Role, err)
	}
	call(owner, http.MethodPatch, second, `{"role":"member"}`, 200)
	if actor, err := authenticate(); err != nil || actor.Role != "member" {
		t.Fatalf("token after demotion: role=%q err=%v", actor.Role, err)
	}

	// Removing signs the member out, revokes their tokens and blocks new sessions.
	if _, err := s.issueRefreshToken(ctx, second); err != nil {
		t.Fatal(err)
	}
	call(owner, http.MethodDelete, second, "", 200)
	if live := refreshTokens(second); live != 0 {
		t.Fatalf("%d sessions survived removal", live)
	}
	if _, err := authenticate(); err == nil {
		t.Fatal("API token still works after its creator was removed")
	}
	if _, err := s.issueRefreshToken(ctx, second); !errors.Is(err, errAccountRemoved) {
		t.Fatalf("new session for a removed member: err=%v", err)
	}
	call(owner, http.MethodDelete, second, "", 404)
	call(owner, http.MethodPatch, second, `{"role":"owner"}`, 404)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, withTenant(httptest.NewRequest(http.MethodGet, "/api/team/members", nil), owner))
	if strings.Contains(response.Body.String(), second) {
		t.Fatalf("removed member still listed: %s", response.Body.String())
	}

	// The workspace's data is kept, and every change is audited.
	var pipelines int
	var actions string
	if err := f.db.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM pipelines WHERE tenant_id=$1),
	  (SELECT string_agg(action, ',' ORDER BY created_at) FROM audit_log WHERE tenant_id=$1)`, f.tenant).Scan(&pipelines, &actions); err != nil {
		t.Fatal(err)
	}
	if pipelines != 1 || actions != "team.member_role_changed,team.member_role_changed,team.member_removed" {
		t.Fatalf("pipelines=%d audit=%q", pipelines, actions)
	}
}
