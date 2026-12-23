-- pgengram 001: roles, identity, grants and the session_user mapping.
--
-- Trust model (see docs/adr/001-boundaries.md):
--   pgengram_owner    NOLOGIN  owns schemas and tables. Never used at runtime.
--   pgengram_exec     NOLOGIN  owns SECURITY DEFINER API functions. Not the table
--                              owner, no BYPASSRLS; every table access is still
--                              filtered by forced row level security.
--   pgengram_runtime  NOLOGIN  group that carries USAGE + EXECUTE on the API only.
--   pgengram_admin    NOLOGIN  group for trusted administration functions.
--   pge_<random>      LOGIN    one opaque login per device, client and project.
--
-- Identity is always derived from session_user, which a non-superuser cannot
-- change. No function accepts a caller-selected principal, role or deployment.

DO $roles$
DECLARE
  role_name text;
  unsafe_role record;
BEGIN
  FOREACH role_name IN ARRAY ARRAY['pgengram_owner', 'pgengram_exec', 'pgengram_runtime', 'pgengram_admin'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = role_name) THEN
      -- Roles belong to the whole server, and the migration lock is per
      -- database. A first install into another database of the same server
      -- may create the role between the check above and this statement.
      BEGIN
        EXECUTE pg_catalog.format(
          'CREATE ROLE %I NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT',
          role_name);
      EXCEPTION WHEN duplicate_object OR unique_violation THEN
        NULL;
      END;
    END IF;
  END LOOP;

  SELECT rolname INTO unsafe_role
    FROM pg_catalog.pg_roles
   WHERE rolname IN ('pgengram_owner', 'pgengram_exec', 'pgengram_runtime', 'pgengram_admin')
     AND (rolsuper OR rolbypassrls OR rolcanlogin OR rolcreaterole OR rolreplication)
   LIMIT 1;
  IF FOUND THEN
    RAISE EXCEPTION 'pgengram: role % already exists with unsafe attributes; refusing to install', unsafe_role.rolname;
  END IF;

  -- A non-superuser installer needs SET on the two object-owning roles.
  IF NOT (SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user) THEN
    EXECUTE pg_catalog.format('GRANT pgengram_owner, pgengram_exec TO %I WITH SET TRUE, INHERIT FALSE', current_user);
    EXECUTE pg_catalog.format('GRANT pgengram_admin TO %I WITH SET TRUE, INHERIT TRUE', current_user);
  END IF;
END
$roles$;

CREATE SCHEMA engram AUTHORIZATION pgengram_owner;
CREATE SCHEMA engram_admin AUTHORIZATION pgengram_owner;

SET LOCAL ROLE pgengram_owner;

REVOKE ALL ON SCHEMA engram, engram_admin FROM PUBLIC;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;
ALTER DEFAULT PRIVILEGES REVOKE ALL ON TABLES FROM PUBLIC;
GRANT USAGE ON SCHEMA engram TO pgengram_exec, pgengram_runtime;
GRANT USAGE ON SCHEMA engram_admin TO pgengram_admin;
GRANT USAGE ON SCHEMA engram TO pgengram_admin;

CREATE TABLE engram.schema_migration (
  migration_version   integer PRIMARY KEY,
  migration_name      text NOT NULL,
  migration_checksum  text NOT NULL,
  applied_at          timestamptz NOT NULL DEFAULT pg_catalog.now()
);
COMMENT ON TABLE engram.schema_migration IS 'Applied pgengram migrations with checksums. Written only by the trusted installer.';

CREATE TABLE engram.deployment (
  is_singleton     boolean PRIMARY KEY DEFAULT true CHECK (is_singleton),
  deployment_id    uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid(),
  deployment_mode  text NOT NULL CHECK (deployment_mode IN ('standard', 'strict')),
  created_at       timestamptz NOT NULL DEFAULT pg_catalog.now()
);
COMMENT ON TABLE engram.deployment IS 'Singleton identity of this installation. strict mode permits restricted workspaces only.';

CREATE TABLE engram.workspace (
  workspace_id      uuid PRIMARY KEY DEFAULT pg_catalog.gen_random_uuid(),
  workspace_name    text NOT NULL UNIQUE CHECK (pg_catalog.length(workspace_name) BETWEEN 1 AND 200),
  workspace_policy  text NOT NULL CHECK (workspace_policy IN ('personal', 'restricted')),
  retention_policy  jsonb NOT NULL DEFAULT '{}'::jsonb,
  created_at        timestamptz NOT NULL DEFAULT pg_catalog.now()
);
COMMENT ON TABLE engram.workspace IS 'Isolation boundary. workspace_policy is fixed at provisioning: personal allows opt-in directed sharing, restricted is project-only.';

CREATE TABLE engram.project (
  workspace_id   uuid NOT NULL REFERENCES engram.workspace (workspace_id),
  project_id     uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid(),
  external_key   text NOT NULL CHECK (pg_catalog.length(external_key) BETWEEN 1 AND 200),
  project_title  text NOT NULL CHECK (pg_catalog.length(project_title) BETWEEN 1 AND 300),
  created_at     timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, project_id),
  UNIQUE (workspace_id, external_key)
);
COMMENT ON TABLE engram.project IS 'Unit of write scope. Titles are not unique and never act as authority.';

CREATE TABLE engram.principal (
  workspace_id     uuid NOT NULL REFERENCES engram.workspace (workspace_id),
  principal_id     uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid(),
  principal_alias  text NOT NULL CHECK (pg_catalog.length(principal_alias) BETWEEN 1 AND 200),
  created_at       timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, principal_id)
);
COMMENT ON TABLE engram.principal IS 'Actor recorded on events and revisions. One per issued device login.';

CREATE TABLE engram.device (
  workspace_id          uuid NOT NULL REFERENCES engram.workspace (workspace_id),
  device_id             uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid(),
  device_alias          text NOT NULL CHECK (pg_catalog.length(device_alias) BETWEEN 1 AND 200),
  allows_borrowed_reads boolean NOT NULL DEFAULT true,
  revoked_at            timestamptz,
  created_at            timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, device_id),
  UNIQUE (workspace_id, device_alias)
);
COMMENT ON TABLE engram.device IS 'A registered computer. A device is a client, never a tenant. allows_borrowed_reads=false keeps a restricted device project-only even inside a personal workspace.';

CREATE TABLE engram.device_login (
  login_name     name PRIMARY KEY,
  login_oid      oid NOT NULL UNIQUE,
  workspace_id   uuid NOT NULL,
  project_id     uuid NOT NULL,
  principal_id   uuid NOT NULL,
  device_id      uuid NOT NULL,
  client_alias   text NOT NULL CHECK (pg_catalog.length(client_alias) BETWEEN 1 AND 100),
  expires_at     timestamptz,
  revoked_at     timestamptz,
  created_at     timestamptz NOT NULL DEFAULT pg_catalog.now(),
  FOREIGN KEY (workspace_id, project_id) REFERENCES engram.project (workspace_id, project_id),
  FOREIGN KEY (workspace_id, principal_id) REFERENCES engram.principal (workspace_id, principal_id),
  FOREIGN KEY (workspace_id, device_id) REFERENCES engram.device (workspace_id, device_id),
  UNIQUE (workspace_id, principal_id)
);
COMMENT ON TABLE engram.device_login IS 'Protected mapping from a PostgreSQL login (session_user) to exactly one principal, device and primary project. login_oid defeats reuse of a dropped role name.';
CREATE INDEX device_login_device_idx ON engram.device_login (workspace_id, device_id);

CREATE TABLE engram.grant_entry (
  workspace_id   uuid NOT NULL,
  project_id     uuid NOT NULL,
  principal_id   uuid NOT NULL,
  capabilities   text[] NOT NULL CHECK (capabilities <@ ARRAY['read', 'write', 'verify']::text[] AND 'read' = ANY (capabilities)),
  expires_at     timestamptz,
  revoked_at     timestamptz,
  created_at     timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, project_id, principal_id),
  FOREIGN KEY (workspace_id, project_id) REFERENCES engram.project (workspace_id, project_id),
  FOREIGN KEY (workspace_id, principal_id) REFERENCES engram.principal (workspace_id, principal_id)
);
COMMENT ON TABLE engram.grant_entry IS 'Capabilities a principal holds on its project. Checked on every request.';

CREATE TABLE engram.personal_share (
  share_id              uuid PRIMARY KEY DEFAULT pg_catalog.gen_random_uuid(),
  workspace_id          uuid NOT NULL,
  source_project_id     uuid NOT NULL,
  recipient_project_id  uuid NOT NULL,
  content_class         text NOT NULL CHECK (content_class IN ('fact', 'preference', 'decision', 'procedure')),
  expires_at            timestamptz,
  revoked_at            timestamptz,
  created_at            timestamptz NOT NULL DEFAULT pg_catalog.now(),
  CHECK (source_project_id <> recipient_project_id),
  FOREIGN KEY (workspace_id, source_project_id) REFERENCES engram.project (workspace_id, project_id),
  FOREIGN KEY (workspace_id, recipient_project_id) REFERENCES engram.project (workspace_id, project_id)
);
COMMENT ON TABLE engram.personal_share IS 'Directed, non-transitive, read-only share of explicitly shareable records between two projects of one personal workspace.';
CREATE UNIQUE INDEX personal_share_active_idx
  ON engram.personal_share (workspace_id, source_project_id, recipient_project_id, content_class)
  WHERE revoked_at IS NULL;
CREATE INDEX personal_share_recipient_idx ON engram.personal_share (workspace_id, recipient_project_id);

-- ---------------------------------------------------------------------------
-- Policy rules enforced in SQL, for administrators as well.
-- ---------------------------------------------------------------------------

CREATE FUNCTION engram._deployment_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
BEGIN
  IF TG_OP = 'UPDATE' THEN
    IF NEW.deployment_id IS DISTINCT FROM OLD.deployment_id OR NEW.deployment_mode IS DISTINCT FROM OLD.deployment_mode THEN
      RAISE EXCEPTION 'pgengram: deployment identity and mode are immutable';
    END IF;
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'pgengram: the deployment row cannot be deleted';
END $$;
CREATE TRIGGER deployment_guard BEFORE UPDATE OR DELETE ON engram.deployment
  FOR EACH ROW EXECUTE FUNCTION engram._deployment_guard();

CREATE FUNCTION engram._workspace_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  current_mode text;
BEGIN
  IF TG_OP = 'UPDATE' THEN
    IF NEW.workspace_policy IS DISTINCT FROM OLD.workspace_policy OR NEW.workspace_id IS DISTINCT FROM OLD.workspace_id THEN
      RAISE EXCEPTION 'pgengram: workspace policy is immutable after provisioning';
    END IF;
    RETURN NEW;
  END IF;
  SELECT deployment_mode INTO current_mode FROM engram.deployment;
  IF current_mode IS NULL THEN
    RAISE EXCEPTION 'pgengram: initialise the deployment before creating workspaces';
  END IF;
  IF current_mode = 'strict' AND NEW.workspace_policy <> 'restricted' THEN
    RAISE EXCEPTION 'pgengram: a strict deployment permits restricted workspaces only';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER workspace_guard BEFORE INSERT OR UPDATE ON engram.workspace
  FOR EACH ROW EXECUTE FUNCTION engram._workspace_guard();

CREATE FUNCTION engram._personal_share_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  share_workspace_policy text;
BEGIN
  IF TG_OP = 'UPDATE' AND (
       NEW.workspace_id IS DISTINCT FROM OLD.workspace_id
    OR NEW.source_project_id IS DISTINCT FROM OLD.source_project_id
    OR NEW.recipient_project_id IS DISTINCT FROM OLD.recipient_project_id
    OR NEW.content_class IS DISTINCT FROM OLD.content_class) THEN
    RAISE EXCEPTION 'pgengram: a share can only be expired or revoked, not redirected';
  END IF;
  SELECT workspace_policy INTO share_workspace_policy FROM engram.workspace WHERE workspace_id = NEW.workspace_id;
  IF share_workspace_policy IS DISTINCT FROM 'personal' THEN
    RAISE EXCEPTION 'pgengram: sharing is only available inside a personal workspace';
  END IF;
  IF (SELECT deployment_mode FROM engram.deployment) IS DISTINCT FROM 'standard' THEN
    RAISE EXCEPTION 'pgengram: sharing is disabled in a strict deployment';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER personal_share_guard BEFORE INSERT OR UPDATE ON engram.personal_share
  FOR EACH ROW EXECUTE FUNCTION engram._personal_share_guard();

-- ---------------------------------------------------------------------------
-- Row level security on identity tables. These policies read device_login
-- directly (never through a helper that reads the same table) so they cannot
-- recurse.
-- ---------------------------------------------------------------------------

ALTER TABLE engram.deployment      ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.deployment      FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.workspace       ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.workspace       FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.project         ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.project         FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.principal       ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.principal       FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.device          ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.device          FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.device_login    ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.device_login    FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.grant_entry     ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.grant_entry     FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.personal_share  ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.personal_share  FORCE ROW LEVEL SECURITY;

GRANT SELECT ON engram.deployment, engram.workspace, engram.project, engram.principal, engram.device,
                engram.device_login, engram.grant_entry, engram.personal_share, engram.schema_migration
  TO pgengram_exec;
GRANT SELECT, INSERT, UPDATE ON engram.deployment, engram.workspace, engram.project, engram.principal, engram.device,
                engram.device_login, engram.grant_entry, engram.personal_share
  TO pgengram_admin;
GRANT SELECT ON engram.schema_migration TO pgengram_admin;

CREATE POLICY admin_all ON engram.deployment     TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY admin_all ON engram.workspace      TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY admin_all ON engram.project        TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY admin_all ON engram.principal      TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY admin_all ON engram.device         TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY admin_all ON engram.device_login   TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY admin_all ON engram.grant_entry    TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY admin_all ON engram.personal_share TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);

CREATE POLICY exec_read ON engram.deployment FOR SELECT TO pgengram_exec
  USING (EXISTS (SELECT 1 FROM engram.device_login dl WHERE dl.login_name = session_user));

CREATE POLICY exec_read ON engram.device_login FOR SELECT TO pgengram_exec
  USING (login_name = session_user);

CREATE POLICY exec_read ON engram.workspace FOR SELECT TO pgengram_exec
  USING (workspace_id IN (SELECT dl.workspace_id FROM engram.device_login dl WHERE dl.login_name = session_user));

CREATE POLICY exec_read ON engram.principal FOR SELECT TO pgengram_exec
  USING (workspace_id IN (SELECT dl.workspace_id FROM engram.device_login dl WHERE dl.login_name = session_user));

CREATE POLICY exec_read ON engram.device FOR SELECT TO pgengram_exec
  USING ((workspace_id, device_id) IN (SELECT dl.workspace_id, dl.device_id FROM engram.device_login dl WHERE dl.login_name = session_user));

CREATE POLICY exec_read ON engram.grant_entry FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id, principal_id) IN
         (SELECT dl.workspace_id, dl.project_id, dl.principal_id FROM engram.device_login dl WHERE dl.login_name = session_user));

CREATE POLICY exec_read ON engram.personal_share FOR SELECT TO pgengram_exec
  USING ((workspace_id, recipient_project_id) IN
         (SELECT dl.workspace_id, dl.project_id FROM engram.device_login dl WHERE dl.login_name = session_user));

-- A project row is readable when it is the login's own project or the source
-- of a share to it (needed only to label a borrowed result).
CREATE POLICY exec_read ON engram.project FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN
           (SELECT dl.workspace_id, dl.project_id FROM engram.device_login dl WHERE dl.login_name = session_user)
      OR (workspace_id, project_id) IN
           (SELECT ps.workspace_id, ps.source_project_id FROM engram.personal_share ps
             WHERE ps.revoked_at IS NULL AND (ps.expires_at IS NULL OR ps.expires_at > pg_catalog.now())));

-- ---------------------------------------------------------------------------
-- Scope helpers used by policies on memory tables (migrations 002, 003).
-- They read only identity tables, whose policies do not call them back.
-- ---------------------------------------------------------------------------

CREATE FUNCTION engram._active_scope()
RETURNS TABLE (workspace_id uuid, project_id uuid, principal_id uuid, device_id uuid,
               capabilities text[], allows_borrowed_reads boolean, workspace_policy text)
LANGUAGE sql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
  SELECT dl.workspace_id, dl.project_id, dl.principal_id, dl.device_id,
         ge.capabilities, dv.allows_borrowed_reads, ws.workspace_policy
    FROM engram.device_login dl
    JOIN engram.device dv ON dv.workspace_id = dl.workspace_id AND dv.device_id = dl.device_id
    JOIN engram.grant_entry ge ON ge.workspace_id = dl.workspace_id AND ge.project_id = dl.project_id
                              AND ge.principal_id = dl.principal_id
    JOIN engram.workspace ws ON ws.workspace_id = dl.workspace_id
   WHERE dl.login_name = session_user
     AND dl.login_oid = (SELECT r.oid FROM pg_catalog.pg_roles r WHERE r.rolname = session_user)
     AND dl.revoked_at IS NULL AND (dl.expires_at IS NULL OR dl.expires_at > pg_catalog.now())
     AND dv.revoked_at IS NULL
     AND ge.revoked_at IS NULL AND (ge.expires_at IS NULL OR ge.expires_at > pg_catalog.now())
$$;
COMMENT ON FUNCTION engram._active_scope() IS 'The single active scope of the authenticated login, or no row when it is unmapped, revoked, expired or its role was recreated.';

CREATE FUNCTION engram._borrowable_sources()
RETURNS TABLE (workspace_id uuid, source_project_id uuid, content_class text)
LANGUAGE sql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
  SELECT ps.workspace_id, ps.source_project_id, ps.content_class
    FROM engram.personal_share ps
    JOIN engram._active_scope() sc
      ON sc.workspace_id = ps.workspace_id AND sc.project_id = ps.recipient_project_id
   WHERE sc.allows_borrowed_reads
     AND sc.workspace_policy = 'personal'
     AND (SELECT d.deployment_mode FROM engram.deployment d) = 'standard'
     AND ps.revoked_at IS NULL AND (ps.expires_at IS NULL OR ps.expires_at > pg_catalog.now())
$$;
COMMENT ON FUNCTION engram._borrowable_sources() IS 'Projects whose explicitly shareable records the active scope may read, by content class. Never transitive.';

GRANT EXECUTE ON FUNCTION engram._active_scope(), engram._borrowable_sources() TO pgengram_exec;
GRANT CREATE ON SCHEMA engram TO pgengram_exec;

RESET ROLE;

-- ---------------------------------------------------------------------------
-- API helper and identity handshake, owned by the non-owner executor.
-- ---------------------------------------------------------------------------

SET LOCAL ROLE pgengram_exec;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

CREATE TYPE engram.request_scope AS (
  deployment_id         uuid,
  workspace_id          uuid,
  project_id            uuid,
  principal_id          uuid,
  device_id             uuid,
  capabilities          text[],
  allows_borrowed_reads boolean,
  workspace_policy      text
);

-- Error codes (SQLSTATE class PE):
--   PE001 access_denied       login is unmapped, revoked, expired or lacks a grant
--   PE002 scope_mismatch      the caller's expected binding is not this login's scope
--   PE003 forbidden           the login lacks the capability for this operation
--   PE004 unavailable         the object is absent or not accessible (indistinguishable)
--   PE005 revision_conflict   stale expected revision; DETAIL carries the current one
--   PE006 validation_failed   malformed or out-of-bounds input, or invalid transition
--   PE007 request_id_reused   same request id with a different payload
CREATE FUNCTION engram._resolve_scope(p_expected_deployment_id uuid, p_expected_project_id uuid, p_required_capability text)
RETURNS engram.request_scope
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  resolved engram.request_scope;
  scope_count integer;
BEGIN
  SELECT pg_catalog.count(*) INTO scope_count FROM engram._active_scope();
  IF scope_count <> 1 THEN
    RAISE EXCEPTION 'pgengram: access denied' USING ERRCODE = 'PE001';
  END IF;
  SELECT (SELECT d.deployment_id FROM engram.deployment d), sc.workspace_id, sc.project_id, sc.principal_id,
         sc.device_id, sc.capabilities, sc.allows_borrowed_reads, sc.workspace_policy
    INTO resolved
    FROM engram._active_scope() sc;
  IF resolved.deployment_id IS NULL THEN
    RAISE EXCEPTION 'pgengram: access denied' USING ERRCODE = 'PE001';
  END IF;
  IF p_expected_deployment_id IS NULL OR p_expected_project_id IS NULL
     OR p_expected_deployment_id <> resolved.deployment_id OR p_expected_project_id <> resolved.project_id THEN
    RAISE EXCEPTION 'pgengram: binding does not match this credential' USING ERRCODE = 'PE002';
  END IF;
  IF NOT (p_required_capability = ANY (resolved.capabilities)) THEN
    RAISE EXCEPTION 'pgengram: operation not permitted for this credential' USING ERRCODE = 'PE003';
  END IF;
  RETURN resolved;
END $$;

CREATE FUNCTION engram._assert_input(p_input jsonb, p_allowed_keys text[], p_required_keys text[])
RETURNS void
LANGUAGE plpgsql IMMUTABLE SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  unexpected_key text;
  missing_key text;
BEGIN
  IF p_input IS NULL OR pg_catalog.jsonb_typeof(p_input) <> 'object' THEN
    RAISE EXCEPTION 'pgengram: input must be a JSON object' USING ERRCODE = 'PE006';
  END IF;
  IF pg_catalog.octet_length(p_input::text) > 32768 THEN
    RAISE EXCEPTION 'pgengram: input exceeds 32768 bytes' USING ERRCODE = 'PE006';
  END IF;
  SELECT k INTO unexpected_key FROM pg_catalog.jsonb_object_keys(p_input) AS k WHERE NOT (k = ANY (p_allowed_keys)) LIMIT 1;
  IF FOUND THEN
    RAISE EXCEPTION 'pgengram: unknown field "%"', pg_catalog.left(unexpected_key, 60) USING ERRCODE = 'PE006';
  END IF;
  SELECT k INTO missing_key FROM pg_catalog.unnest(p_required_keys) AS k
   WHERE NOT (p_input ? k) OR pg_catalog.jsonb_typeof(p_input -> k) = 'null' LIMIT 1;
  IF FOUND THEN
    RAISE EXCEPTION 'pgengram: missing required field "%"', missing_key USING ERRCODE = 'PE006';
  END IF;
END $$;

CREATE FUNCTION engram.whoami(p_expected_deployment_id uuid, p_expected_project_id uuid)
RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp SET jit = off AS $$
DECLARE
  scope engram.request_scope;
  identity jsonb;
BEGIN
  scope := engram._resolve_scope(p_expected_deployment_id, p_expected_project_id, 'read');
  SELECT pg_catalog.jsonb_build_object(
           'deployment_id', scope.deployment_id,
           'deployment_mode', (SELECT d.deployment_mode FROM engram.deployment d),
           'schema_version', (SELECT pg_catalog.max(m.migration_version) FROM engram.schema_migration m),
           'workspace_id', scope.workspace_id,
           'workspace_policy', scope.workspace_policy,
           'project_id', scope.project_id,
           'project_external_key', pr.external_key,
           'project_title', pr.project_title,
           'principal_alias', pn.principal_alias,
           'device_alias', dv.device_alias,
           'client_alias', dl.client_alias,
           'capabilities', pg_catalog.to_jsonb(scope.capabilities),
           'read_only', NOT ('write' = ANY (scope.capabilities)),
           'borrowed_reads_enabled', EXISTS (SELECT 1 FROM engram._borrowable_sources()))
    INTO identity
    FROM engram.device_login dl
    JOIN engram.project pr ON pr.workspace_id = dl.workspace_id AND pr.project_id = dl.project_id
    JOIN engram.principal pn ON pn.workspace_id = dl.workspace_id AND pn.principal_id = dl.principal_id
    JOIN engram.device dv ON dv.workspace_id = dl.workspace_id AND dv.device_id = dl.device_id
   WHERE dl.login_name = session_user;
  RETURN identity;
END $$;
COMMENT ON FUNCTION engram.whoami(uuid, uuid) IS 'Identity handshake. Returns the scope of the authenticated login only when the expected binding matches; otherwise PE002.';

GRANT EXECUTE ON FUNCTION engram.whoami(uuid, uuid) TO pgengram_runtime;

RESET ROLE;

-- ---------------------------------------------------------------------------
-- Trusted administration. SECURITY INVOKER: the caller needs pgengram_admin
-- (or superuser) plus CREATEROLE. Never granted to runtime logins and never
-- exposed through MCP.
-- ---------------------------------------------------------------------------

SET LOCAL ROLE pgengram_owner;
REVOKE CREATE ON SCHEMA engram FROM pgengram_exec;

CREATE FUNCTION engram_admin.init_deployment(p_deployment_mode text)
RETURNS uuid
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  new_deployment_id uuid;
BEGIN
  IF EXISTS (SELECT 1 FROM engram.deployment) THEN
    RAISE EXCEPTION 'pgengram: deployment is already initialised';
  END IF;
  INSERT INTO engram.deployment (deployment_mode) VALUES (p_deployment_mode) RETURNING deployment_id INTO new_deployment_id;
  RETURN new_deployment_id;
END $$;

CREATE FUNCTION engram_admin.create_workspace(p_workspace_name text, p_workspace_policy text)
RETURNS uuid
LANGUAGE sql SET search_path = pg_catalog, engram, pg_temp AS $$
  INSERT INTO engram.workspace (workspace_name, workspace_policy) VALUES (p_workspace_name, p_workspace_policy)
  RETURNING workspace_id
$$;

CREATE FUNCTION engram_admin.create_project(p_workspace_id uuid, p_external_key text, p_project_title text)
RETURNS uuid
LANGUAGE sql SET search_path = pg_catalog, engram, pg_temp AS $$
  INSERT INTO engram.project (workspace_id, external_key, project_title) VALUES (p_workspace_id, p_external_key, p_project_title)
  RETURNING project_id
$$;

CREATE FUNCTION engram_admin.register_device(p_workspace_id uuid, p_device_alias text, p_allows_borrowed_reads boolean)
RETURNS uuid
LANGUAGE sql SET search_path = pg_catalog, engram, pg_temp AS $$
  INSERT INTO engram.device (workspace_id, device_alias, allows_borrowed_reads)
  VALUES (p_workspace_id, p_device_alias, p_allows_borrowed_reads)
  RETURNING device_id
$$;

-- The password never reaches the server in clear text: the client derives a
-- SCRAM-SHA-256 verifier locally and only the verifier is accepted here.
CREATE FUNCTION engram_admin.issue_device_login(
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
BEGIN
  IF p_scram_verifier IS NULL
     OR p_scram_verifier !~ '^SCRAM-SHA-256\$[0-9]+:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+$' THEN
    RAISE EXCEPTION 'pgengram: a SCRAM-SHA-256 verifier is required; clear-text passwords are refused';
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
    new_login_name, p_scram_verifier);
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

CREATE FUNCTION engram_admin._disable_login(p_login_name name)
RETURNS integer
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  terminated_session_count integer := 0;
BEGIN
  UPDATE engram.device_login SET revoked_at = pg_catalog.now() WHERE login_name = p_login_name AND revoked_at IS NULL;
  UPDATE engram.grant_entry ge SET revoked_at = pg_catalog.now()
    FROM engram.device_login dl
   WHERE dl.login_name = p_login_name AND ge.workspace_id = dl.workspace_id AND ge.project_id = dl.project_id
     AND ge.principal_id = dl.principal_id AND ge.revoked_at IS NULL;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles r WHERE r.rolname = p_login_name) THEN
    EXECUTE pg_catalog.format('ALTER ROLE %I NOLOGIN', p_login_name);
    BEGIN
      SELECT pg_catalog.count(*) INTO terminated_session_count
        FROM (SELECT pg_catalog.pg_terminate_backend(a.pid)
                FROM pg_catalog.pg_stat_activity a
               WHERE a.usename = p_login_name AND a.pid <> pg_catalog.pg_backend_pid()) AS terminated;
    EXCEPTION WHEN insufficient_privilege THEN
      -- The mapping is already revoked, so the next request on a surviving
      -- session fails with PE001. -1 tells the administrator to reconnect-kill manually.
      terminated_session_count := -1;
    END;
  END IF;
  RETURN terminated_session_count;
END $$;

CREATE FUNCTION engram_admin.revoke_device_login(p_login_name name)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM engram.device_login dl WHERE dl.login_name = p_login_name) THEN
    RAISE EXCEPTION 'pgengram: unknown device login';
  END IF;
  RETURN pg_catalog.jsonb_build_object('logins_revoked', 1,
                                       'sessions_terminated', engram_admin._disable_login(p_login_name));
END $$;

CREATE FUNCTION engram_admin.revoke_device(p_workspace_id uuid, p_device_id uuid)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  device_login_row record;
  revoked_login_count integer := 0;
  terminated_session_count integer := 0;
  one_login_terminated integer;
BEGIN
  UPDATE engram.device SET revoked_at = coalesce(revoked_at, pg_catalog.now())
   WHERE workspace_id = p_workspace_id AND device_id = p_device_id;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'pgengram: unknown device';
  END IF;
  FOR device_login_row IN
    SELECT dl.login_name FROM engram.device_login dl WHERE dl.workspace_id = p_workspace_id AND dl.device_id = p_device_id
  LOOP
    one_login_terminated := engram_admin._disable_login(device_login_row.login_name);
    revoked_login_count := revoked_login_count + 1;
    IF one_login_terminated < 0 OR terminated_session_count < 0 THEN
      terminated_session_count := -1;
    ELSE
      terminated_session_count := terminated_session_count + one_login_terminated;
    END IF;
  END LOOP;
  RETURN pg_catalog.jsonb_build_object('logins_revoked', revoked_login_count, 'sessions_terminated', terminated_session_count);
END $$;

CREATE FUNCTION engram_admin.grant_share(p_workspace_id uuid, p_source_project_id uuid, p_recipient_project_id uuid,
                                         p_content_class text, p_expires_at timestamptz)
RETURNS uuid
LANGUAGE sql SET search_path = pg_catalog, engram, pg_temp AS $$
  INSERT INTO engram.personal_share (workspace_id, source_project_id, recipient_project_id, content_class, expires_at)
  VALUES (p_workspace_id, p_source_project_id, p_recipient_project_id, p_content_class, p_expires_at)
  RETURNING share_id
$$;

CREATE FUNCTION engram_admin.revoke_share(p_share_id uuid)
RETURNS boolean
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
BEGIN
  UPDATE engram.personal_share SET revoked_at = pg_catalog.now() WHERE share_id = p_share_id AND revoked_at IS NULL;
  RETURN FOUND;
END $$;

GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA engram_admin TO pgengram_admin;

RESET ROLE;
