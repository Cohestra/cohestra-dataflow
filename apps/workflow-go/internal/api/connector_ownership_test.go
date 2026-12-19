package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dataflow-poc/workflow-go/internal/model"
	"github.com/google/uuid"
)

// OAuth connections carry the connecting member's personal Drive and OneDrive
// access, so another member must not browse, preview or delete them.
func TestControlConnectionOwnershipForBrowseAndDelete(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	second := uuid.NewString()
	if _, err := f.db.Pool.Exec(ctx, `INSERT INTO users(id,tenant_id,email,role) VALUES($1,$2,$3,'member')`, second, f.tenant, second+"@fixture.invalid"); err != nil {
		t.Fatal(err)
	}
	connection := func(user, provider string) string {
		t.Helper()
		var id string
		if err := f.db.Pool.QueryRow(ctx, `INSERT INTO connector_instances(tenant_id,user_id,kind,provider,provider_account_email) VALUES($1,$2,'oauth',$3,$4) RETURNING id`, f.tenant, user, provider, uuid.NewString()+"@fixture.invalid").Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	google := connection(f.user, "google")
	microsoft := connection(f.user, "microsoft")
	first := model.TenantContext{TenantID: f.tenant, UserID: f.user, Role: "member"}
	other := model.TenantContext{TenantID: f.tenant, UserID: second, Role: "member"}
	owner := model.TenantContext{TenantID: f.tenant, UserID: second, Role: "owner"}
	s := &Server{DB: f.app}
	mux := http.NewServeMux()
	s.registerConnectors(mux)
	call := func(actor model.TenantContext, method, path string) int {
		t.Helper()
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, withTenant(httptest.NewRequest(method, path, nil), actor))
		// The drive list answers 200 with no drives when there is no usable
		// connection. That reveals nothing, so count it as not found.
		if response.Code == http.StatusOK && (strings.HasPrefix(path, "/api/connectors/microsoft/drives?") || path == "/api/connectors/microsoft/drives") {
			if strings.Contains(response.Body.String(), `"drives":[]`) {
				return http.StatusNotFound
			}
		}
		return response.Code
	}

	// The first member's connection is picked for them, with or without an id.
	for _, id := range []string{google, ""} {
		request := httptest.NewRequest(http.MethodGet, "/api/connectors/google/spreadsheets?connectionId="+id, nil)
		row, err := s.pickOAuth(withTenant(request, first), "google")
		if err != nil || row == nil || stringValue(row["id"]) != google {
			t.Fatalf("own connection not picked: id=%q row=%v err=%v", id, row, err)
		}
	}

	// Browse and preview: the second member gets 404 whether or not they name it.
	for _, path := range []string{
		"/api/connectors/google/spreadsheets?connectionId=" + google,
		"/api/connectors/google/spreadsheets",
		"/api/connectors/google/spreadsheets/x/sheets?connectionId=" + google,
		"/api/connectors/google/spreadsheets/x/sheets/y/preview?connectionId=" + google,
		"/api/connectors/google/drive/folders?connectionId=" + google,
		"/api/connectors/google/drive/files/x/preview?connectionId=" + google,
		"/api/connectors/microsoft/drives?connectionId=" + microsoft,
		"/api/connectors/microsoft/drives",
		"/api/connectors/microsoft/drives/x/items?connectionId=" + microsoft,
		"/api/connectors/microsoft/workbooks/x/sheets?driveId=d&connectionId=" + microsoft,
		"/api/connectors/microsoft/workbooks/x/sheets/y/preview?driveId=d&connectionId=" + microsoft,
	} {
		if code := call(other, http.MethodGet, path); code != http.StatusNotFound {
			t.Fatalf("GET %s by another member: status=%d want=404", path, code)
		}
		if code := call(owner, http.MethodGet, path); code != http.StatusNotFound {
			t.Fatalf("GET %s by a workspace owner: status=%d want=404", path, code)
		}
	}

	// Delete: another member gets 404; the creator and a workspace owner can.
	if code := call(other, http.MethodDelete, "/api/connectors/"+google); code != http.StatusNotFound {
		t.Fatalf("delete by another member: status=%d want=404", code)
	}
	if code := call(first, http.MethodDelete, "/api/connectors/"+google); code != http.StatusOK {
		t.Fatalf("delete by creator: status=%d want=200", code)
	}
	if code := call(owner, http.MethodDelete, "/api/connectors/"+microsoft); code != http.StatusOK {
		t.Fatalf("delete by workspace owner: status=%d want=200", code)
	}
	var remaining, audits int
	if err := f.db.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM connector_instances WHERE tenant_id=$1),(SELECT count(*) FROM audit_log WHERE tenant_id=$1 AND action='connector.deleted')`, f.tenant).Scan(&remaining, &audits); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 || audits != 2 {
		t.Fatalf("remaining connections=%d connector.deleted audits=%d, want 0 and 2", remaining, audits)
	}
}
