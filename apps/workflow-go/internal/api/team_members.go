package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var errLastOwner = &HTTPError{Status: http.StatusConflict, Message: "a workspace needs at least one owner"}

// lockMember locks the workspace, so concurrent changes cannot remove or
// demote its last two owners at once, and returns the member's current role.
func lockMember(ctx context.Context, tx pgx.Tx, tenantID, userID string) (string, error) {
	if _, err := uuid.Parse(userID); err != nil {
		return "", notFound(ErrNotFound, "member not found")
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tenants WHERE id=$1 FOR UPDATE`, tenantID); err != nil {
		return "", err
	}
	var role string
	err := tx.QueryRow(ctx, `SELECT role FROM users WHERE id=$1 AND tenant_id=$2 AND disabled_at IS NULL FOR UPDATE`, userID, tenantID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", notFound(ErrNotFound, "member not found")
	}
	return role, err
}

// requireAnotherOwner refuses a change that would leave the workspace
// without an active owner.
func requireAnotherOwner(ctx context.Context, tx pgx.Tx, tenantID, userID string) error {
	var others int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE tenant_id=$1 AND role='owner' AND disabled_at IS NULL AND id<>$2`, tenantID, userID).Scan(&others); err != nil {
		return err
	}
	if others == 0 {
		return errLastOwner
	}
	return nil
}

// memberRemove disables a member and signs them out everywhere. Their
// pipelines, connections and audit history are kept.
func (s *Server) memberRemove(w http.ResponseWriter, r *http.Request) error {
	tenant, id := tenantFrom(r), r.PathValue("id")
	var role string
	err := s.DB.TenantTx(r.Context(), tenant.TenantID, func(tx pgx.Tx) error {
		var err error
		if role, err = lockMember(r.Context(), tx, tenant.TenantID, id); err != nil {
			return err
		}
		if role == "owner" {
			if err := requireAnotherOwner(r.Context(), tx, tenant.TenantID, id); err != nil {
				return err
			}
		}
		for _, statement := range []string{
			`UPDATE users SET disabled_at=now() WHERE id=$1`,
			`UPDATE refresh_tokens SET revoked_at=now() WHERE user_id=$1 AND revoked_at IS NULL`,
			`UPDATE api_tokens SET revoked_at=now() WHERE created_by=$1 AND revoked_at IS NULL`,
		} {
			if _, err := tx.Exec(r.Context(), statement, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.audit(r.Context(), tenant, "team.member_removed", id, map[string]string{"role": role}, r)
	jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
	return nil
}

// memberUpdate changes a member's role. Their sessions are signed out so the
// new role applies within one access-token lifetime, and their API tokens
// are capped at the new role.
func (s *Server) memberUpdate(w http.ResponseWriter, r *http.Request) error {
	var body struct{ Role string }
	if !decodeJSON(w, r, &body) {
		return nil
	}
	if body.Role != "owner" && body.Role != "member" {
		return badRequest(ErrInvalidRequest, "role must be owner or member")
	}
	tenant, id := tenantFrom(r), r.PathValue("id")
	var previous string
	err := s.DB.TenantTx(r.Context(), tenant.TenantID, func(tx pgx.Tx) error {
		var err error
		if previous, err = lockMember(r.Context(), tx, tenant.TenantID, id); err != nil || previous == body.Role {
			return err
		}
		if previous == "owner" {
			if err := requireAnotherOwner(r.Context(), tx, tenant.TenantID, id); err != nil {
				return err
			}
			if _, err := tx.Exec(r.Context(), `UPDATE api_tokens SET role='member' WHERE created_by=$1 AND role='owner'`, id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(r.Context(), `UPDATE users SET role=$2 WHERE id=$1`, id, body.Role); err != nil {
			return err
		}
		_, err = tx.Exec(r.Context(), `UPDATE refresh_tokens SET revoked_at=now() WHERE user_id=$1 AND revoked_at IS NULL`, id)
		return err
	})
	if err != nil {
		return err
	}
	if previous != body.Role {
		s.audit(r.Context(), tenant, "team.member_role_changed", id, map[string]string{"from": previous, "to": body.Role}, r)
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{"ok": true, "role": body.Role})
	return nil
}
