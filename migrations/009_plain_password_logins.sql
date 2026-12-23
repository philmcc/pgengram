-- pgengram 009: logins on services that refuse a password verifier.
--
-- pgengram creates each login with a SCRAM-SHA-256 verifier computed on the
-- owner's computer, so the password itself never reaches the server. Some
-- managed services (Neon is one) intercept CREATE ROLE and accept only a
-- clear-text password. The two issuing functions now also accept a generated
-- password in a marked plain form, "pgengram-plain:" followed by at least 43
-- URL-safe characters (32 random bytes). The client always tries the
-- verifier first and uses the plain form only when the server has refused
-- it. Nothing else about the functions changes.

SET LOCAL ROLE pgengram_owner;

CREATE OR REPLACE FUNCTION engram_admin.issue_device_login(
  p_workspace_id uuid, p_project_id uuid, p_device_id uuid, p_client_alias text,
  p_capabilities text[], p_scram_verifier text, p_expires_at timestamptz)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  new_login_name text := 'pge_' || pg_catalog.substr(pg_catalog.replace(pg_catalog.gen_random_uuid()::text, '-', ''), 1, 24);
  new_principal_id uuid;
  device_alias_text text;
  device_revoked_at timestamptz;
  new_login_oid oid;
  login_password text;
BEGIN
  IF p_scram_verifier ~ '^SCRAM-SHA-256\$[0-9]+:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+$' THEN
    login_password := p_scram_verifier;
  ELSIF p_scram_verifier ~ '^pgengram-plain:[A-Za-z0-9_-]{43,128}$' THEN
    -- The marked form: a generated password in clear text, for a service
    -- that will not take a verifier. The client sends it only after the
    -- server has refused the verifier.
    login_password := pg_catalog.substr(p_scram_verifier, pg_catalog.length('pgengram-plain:') + 1);
  ELSE
    RAISE EXCEPTION 'pgengram: a SCRAM-SHA-256 verifier, or a generated password in the marked plain form, is required';
  END IF;
  IF p_expires_at IS NOT NULL AND p_expires_at <= pg_catalog.now() THEN
    RAISE EXCEPTION 'pgengram: expiry must be in the future';
  END IF;
  SELECT dv.device_alias, dv.revoked_at INTO device_alias_text, device_revoked_at
    FROM engram.device dv WHERE dv.workspace_id = p_workspace_id AND dv.device_id = p_device_id;
  IF device_alias_text IS NULL OR device_revoked_at IS NOT NULL THEN
    RAISE EXCEPTION 'pgengram: device is unknown in this workspace or revoked';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM engram.project pr WHERE pr.workspace_id = p_workspace_id AND pr.project_id = p_project_id) THEN
    RAISE EXCEPTION 'pgengram: project is unknown in this workspace';
  END IF;

  EXECUTE pg_catalog.format(
    'CREATE ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT CONNECTION LIMIT 4 PASSWORD %L',
    new_login_name, login_password);
  IF p_expires_at IS NOT NULL THEN
    EXECUTE pg_catalog.format('ALTER ROLE %I VALID UNTIL %L', new_login_name, p_expires_at);
  END IF;
  -- INHERIT gives USAGE + EXECUTE; SET FALSE forbids SET ROLE to the group.
  EXECUTE pg_catalog.format('GRANT pgengram_runtime TO %I WITH INHERIT TRUE, SET FALSE', new_login_name);
  SELECT r.oid INTO new_login_oid FROM pg_catalog.pg_roles r WHERE r.rolname = new_login_name;

  INSERT INTO engram.principal (workspace_id, principal_alias)
  VALUES (p_workspace_id, device_alias_text || '/' || p_client_alias)
  RETURNING principal_id INTO new_principal_id;

  INSERT INTO engram.device_login (login_name, login_oid, workspace_id, project_id, principal_id, device_id, client_alias, expires_at)
  VALUES (new_login_name, new_login_oid, p_workspace_id, p_project_id, new_principal_id, p_device_id, p_client_alias, p_expires_at);

  INSERT INTO engram.grant_entry (workspace_id, project_id, principal_id, capabilities, expires_at)
  VALUES (p_workspace_id, p_project_id, new_principal_id, p_capabilities, p_expires_at);

  RETURN pg_catalog.jsonb_build_object('login_name', new_login_name, 'principal_id', new_principal_id);
END $$;

CREATE OR REPLACE FUNCTION engram_admin.issue_agent_login(
  p_workspace_id uuid, p_device_id uuid, p_agent_kind text,
  p_capabilities text[], p_scram_verifier text, p_expires_at timestamptz)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  new_login_name text := 'pga_' || pg_catalog.substr(pg_catalog.replace(pg_catalog.gen_random_uuid()::text, '-', ''), 1, 24);
  new_principal_id uuid;
  device_alias_text text;
  device_revoked_at timestamptz;
  new_login_oid oid;
  login_password text;
BEGIN
  IF p_scram_verifier ~ '^SCRAM-SHA-256\$[0-9]+:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+$' THEN
    login_password := p_scram_verifier;
  ELSIF p_scram_verifier ~ '^pgengram-plain:[A-Za-z0-9_-]{43,128}$' THEN
    -- The marked form: a generated password in clear text, for a service
    -- that will not take a verifier. The client sends it only after the
    -- server has refused the verifier.
    login_password := pg_catalog.substr(p_scram_verifier, pg_catalog.length('pgengram-plain:') + 1);
  ELSE
    RAISE EXCEPTION 'pgengram: a SCRAM-SHA-256 verifier, or a generated password in the marked plain form, is required';
  END IF;
  IF p_expires_at IS NOT NULL AND p_expires_at <= pg_catalog.now() THEN
    RAISE EXCEPTION 'pgengram: expiry must be in the future';
  END IF;
  IF p_agent_kind IS NULL OR p_agent_kind !~ '^[a-z0-9-]{1,40}$' THEN
    RAISE EXCEPTION 'pgengram: agent kind must be lower-case letters, digits and hyphens';
  END IF;
  IF (SELECT d.deployment_mode FROM engram.deployment d) IS DISTINCT FROM 'standard' THEN
    RAISE EXCEPTION 'pgengram: agent logins are not available in a strict deployment';
  END IF;
  SELECT dv.device_alias, dv.revoked_at INTO device_alias_text, device_revoked_at
    FROM engram.device dv WHERE dv.workspace_id = p_workspace_id AND dv.device_id = p_device_id;
  IF device_alias_text IS NULL OR device_revoked_at IS NOT NULL THEN
    RAISE EXCEPTION 'pgengram: device is unknown in this workspace or revoked';
  END IF;

  -- One agent may run several sessions at once, each with a tool server, a
  -- sender and a briefing call, so the limit is higher than a project login's.
  EXECUTE pg_catalog.format(
    'CREATE ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT CONNECTION LIMIT 16 PASSWORD %L',
    new_login_name, login_password);
  IF p_expires_at IS NOT NULL THEN
    EXECUTE pg_catalog.format('ALTER ROLE %I VALID UNTIL %L', new_login_name, p_expires_at);
  END IF;
  EXECUTE pg_catalog.format('GRANT pgengram_runtime TO %I WITH INHERIT TRUE, SET FALSE', new_login_name);
  SELECT r.oid INTO new_login_oid FROM pg_catalog.pg_roles r WHERE r.rolname = new_login_name;

  INSERT INTO engram.principal (workspace_id, principal_alias)
  VALUES (p_workspace_id, device_alias_text || '/' || p_agent_kind)
  RETURNING principal_id INTO new_principal_id;

  INSERT INTO engram.agent_login (login_name, login_oid, workspace_id, principal_id, device_id, agent_kind, capabilities, expires_at)
  VALUES (new_login_name, new_login_oid, p_workspace_id, new_principal_id, p_device_id, p_agent_kind, p_capabilities, p_expires_at);

  RETURN pg_catalog.jsonb_build_object('login_name', new_login_name, 'principal_id', new_principal_id);
END $$;

RESET ROLE;
