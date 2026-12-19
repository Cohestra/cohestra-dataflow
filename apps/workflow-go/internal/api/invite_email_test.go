package api

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/dataflow-poc/workflow-go/internal/model"
	"github.com/google/uuid"
)

// fakeSMTP accepts mail on a local port and keeps each message body.
func fakeSMTP(t *testing.T) (host, port string, messages func() []string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	var mu sync.Mutex
	var bodies []string
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				reply := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
				reply("220 fixture")
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					switch command := strings.ToUpper(strings.TrimSpace(line)); {
					case strings.HasPrefix(command, "EHLO"), strings.HasPrefix(command, "HELO"):
						reply("250 fixture")
					case command == "DATA":
						reply("354 go ahead")
						var body strings.Builder
						for {
							data, err := reader.ReadString('\n')
							if err != nil {
								return
							}
							if data == ".\r\n" {
								break
							}
							body.WriteString(data)
						}
						mu.Lock()
						bodies = append(bodies, body.String())
						mu.Unlock()
						reply("250 queued")
					case command == "QUIT":
						reply("221 bye")
						return
					default:
						reply("250 ok")
					}
				}
			}(conn)
		}
	}()
	host, port, _ = net.SplitHostPort(listener.Addr().String())
	return host, port, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

func TestPublicEntryInvitationEmailCaseAndSpaces(t *testing.T) {
	ctx, db, app := openPublicEntryFixture(t)
	t.Setenv("AUTH_PASSWORD_ENABLED", "true")
	tenant, inviter := uuid.NewString(), uuid.NewString()
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(ctx, `DELETE FROM audit_log WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM user_invitations WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM refresh_tokens WHERE user_id IN (SELECT id FROM users WHERE tenant_id=$1)`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM users WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM tenants WHERE id=$1`, tenant)
	})
	inviterEmail := "inviter-" + inviter + "@fixture.invalid"
	if _, err := db.Pool.Exec(ctx, `INSERT INTO tenants(id,name) VALUES($1,'invite case fixture')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO users(id,tenant_id,email,role,email_verified) VALUES($1,$2,$3,'owner',true)`, inviter, tenant, inviterEmail); err != nil {
		t.Fatal(err)
	}
	host, port, sent := fakeSMTP(t)
	server := &Server{DB: app}
	server.Config.SMTPHost, server.Config.SMTPPort, server.Config.SMTPFrom = host, port, "dataflow@fixture.invalid"
	server.Config.AppURL = "https://app.fixture.invalid"
	mux := http.NewServeMux()
	server.registerTeam(mux)
	owner := model.TenantContext{TenantID: tenant, UserID: inviter, Role: "owner"}
	call := func(method, path, body string, want int) {
		t.Helper()
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, withTenant(httptest.NewRequest(method, path, strings.NewReader(body)), owner))
		if response.Code != want {
			t.Fatalf("%s %s %s: status=%d want=%d body=%s", method, path, body, response.Code, want, response.Body.String())
		}
	}
	pending := func(email string) int {
		t.Helper()
		var count int
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM user_invitations WHERE tenant_id=$1 AND email=$2 AND accepted_at IS NULL`, tenant, email).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	// Only one plain address is accepted, and an existing account is found
	// whatever the case.
	call(http.MethodPost, "/api/team/invitations", `{"email":"a@fixture.invalid, b@fixture.invalid"}`, 400)
	call(http.MethodPost, "/api/team/invitations", `{"email":"Bob <bob@fixture.invalid>"}`, 400)
	call(http.MethodPost, "/api/team/invitations", `{"email":"`+strings.ToUpper(inviterEmail)+`"}`, 409)

	// An invitation typed with capitals and spaces is stored normalised and
	// can be accepted by password sign-up.
	bob := "bob-" + uuid.NewString() + "@fixture.invalid"
	call(http.MethodPost, "/api/team/invitations", `{"email":"  `+strings.ToUpper(bob)+` "}`, 201)
	if pending(bob) != 1 {
		t.Fatal("invitation was not stored with the normalised email")
	}
	messages := sent()
	match := regexp.MustCompile(`accept-invite\?token=([^"]+)`).FindStringSubmatch(messages[len(messages)-1])
	if match == nil {
		t.Fatalf("no invite link in %q", messages)
	}
	token, err := url.QueryUnescape(match[1])
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	body := `{"email":" ` + strings.ToUpper(bob[:1]) + bob[1:] + `","password":"fixture-password","inviteToken":"` + token + `"}`
	handle(server.registerPassword)(response, httptest.NewRequest(http.MethodPost, "/api/auth/register", strings.NewReader(body)))
	if response.Code >= 300 {
		t.Fatalf("password sign-up with the invite: status=%d body=%s", response.Code, response.Body.String())
	}
	var gotTenant, role string
	if err := db.Pool.QueryRow(ctx, `SELECT tenant_id,role FROM users WHERE email=$1`, bob).Scan(&gotTenant, &role); err != nil || gotTenant != tenant || role != "member" {
		t.Fatalf("password invitee: tenant=%s role=%s err=%v, want %s member", gotTenant, role, err, tenant)
	}

	// Google/OIDC sign-in joins the workspace too, instead of creating one.
	carol := "carol-" + uuid.NewString() + "@fixture.invalid"
	call(http.MethodPost, "/api/team/invitations", `{"email":"`+strings.ToUpper(carol)+`"}`, 201)
	request := httptest.NewRequest(http.MethodGet, "/api/auth/google/callback", nil)
	userID, err := server.resolveIdentity(request, "google_sub", "sub-"+uuid.NewString(), carol, "google")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT tenant_id,role FROM users WHERE id=$1`, userID).Scan(&gotTenant, &role); err != nil || gotTenant != tenant || role != "member" {
		t.Fatalf("OAuth invitee: tenant=%s role=%s err=%v, want %s member", gotTenant, role, err, tenant)
	}

	// Revoking matches whatever case the owner types.
	dave := "dave-" + uuid.NewString() + "@fixture.invalid"
	call(http.MethodPost, "/api/team/invitations", `{"email":"`+dave+`"}`, 201)
	call(http.MethodDelete, "/api/team/invitations/"+url.PathEscape(strings.ToUpper(dave)), "", 200)
	if pending(dave) != 0 {
		t.Fatal("revoking with different case left the invitation pending")
	}

	// The database refuses an unnormalised email, so this cannot recur.
	if _, err := db.Pool.Exec(context.Background(), `INSERT INTO user_invitations(token_hash,tenant_id,invited_by,email,role,expires_at) VALUES($1,$2,$3,'Eve@Fixture.invalid','member',now()+interval '1 hour')`, uuid.NewString(), tenant, inviter); err == nil {
		t.Fatal("an invitation with capitals was stored")
	}
}
