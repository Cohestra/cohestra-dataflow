-- Sign-up and Google/OIDC sign-in look invitations up by the lowercased,
-- trimmed email, but invitations stored the address as the owner typed it,
-- so an invite to "Bob@Example.com" could never be accepted. The API now
-- normalises on create; this fixes pending rows and keeps it that way.
UPDATE user_invitations SET email = lower(btrim(email)) WHERE email <> lower(btrim(email));

ALTER TABLE user_invitations DROP CONSTRAINT IF EXISTS user_invitations_email_normalised;
ALTER TABLE user_invitations ADD CONSTRAINT user_invitations_email_normalised
  CHECK (email = lower(btrim(email)));

-- Callers already pass a lowercased email; normalising here as well means a
-- future caller that forgets cannot silently miss the invitation.
CREATE OR REPLACE FUNCTION claim_email_invitation(p_email TEXT)
RETURNS TABLE (tenant_id UUID, role TEXT)
LANGUAGE plpgsql SECURITY DEFINER SET search_path=public AS $$
BEGIN
  RETURN QUERY
  UPDATE user_invitations i SET accepted_at=now()
   WHERE i.token_hash = (
     SELECT c.token_hash FROM user_invitations c
      WHERE c.email=lower(btrim(p_email)) AND c.accepted_at IS NULL AND c.expires_at>now()
      ORDER BY c.expires_at DESC LIMIT 1 FOR UPDATE)
  RETURNING i.tenant_id, i.role;
END $$;
REVOKE ALL ON FUNCTION claim_email_invitation(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION claim_email_invitation(TEXT) TO dataflow_app;
