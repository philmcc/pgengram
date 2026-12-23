-- pgengram 013: workspaces for a host application.
--   engram_host.ensure_workspace   find or create the workspace for a key
--
-- A host application keeps pgengram inside its own database and decides who
-- its people are. It names a workspace by a key of its own choosing. Its
-- login is a member of pgengram_host, which can execute the functions in
-- engram_host and nothing else: it holds no right on any table, on engram or
-- on engram_admin. The functions run as pgengram_admin, because setting up a
-- workspace is administration. No device or agent login can call them.
--
-- pgengram_host is trusted to state which workspace a call is for. Never
-- grant it to a login that a person or an agent uses directly.

DO $roles$
DECLARE
  unsafe_role record;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'pgengram_host') THEN
    -- As in 001: another database of this server may create it first.
    BEGIN
      CREATE ROLE pgengram_host NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT;
    EXCEPTION WHEN duplicate_object OR unique_violation THEN
      NULL;
    END;
  END IF;

  SELECT rolname INTO unsafe_role
    FROM pg_catalog.pg_roles
   WHERE rolname = 'pgengram_host'
     AND (rolsuper OR rolbypassrls OR rolcanlogin OR rolcreaterole OR rolcreatedb OR rolreplication);
  IF FOUND THEN
    RAISE EXCEPTION 'pgengram: role % already exists with unsafe attributes; refusing to install', unsafe_role.rolname;
  END IF;

  IF NOT (SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user) THEN
    EXECUTE pg_catalog.format('GRANT pgengram_host TO %I WITH SET TRUE, INHERIT TRUE', current_user);
  END IF;
END
$roles$;

CREATE SCHEMA engram_host AUTHORIZATION pgengram_owner;

SET LOCAL ROLE pgengram_owner;

REVOKE ALL ON SCHEMA engram_host FROM PUBLIC;
GRANT USAGE ON SCHEMA engram_host TO pgengram_host;

CREATE TABLE engram.host_workspace (
  workspace_key  text PRIMARY KEY CHECK (pg_catalog.length(workspace_key) BETWEEN 1 AND 400),
  workspace_id   uuid NOT NULL UNIQUE REFERENCES engram.workspace (workspace_id),
  project_id     uuid NOT NULL,
  device_id      uuid NOT NULL,
  FOREIGN KEY (workspace_id, project_id) REFERENCES engram.project (workspace_id, project_id),
  FOREIGN KEY (workspace_id, device_id) REFERENCES engram.device (workspace_id, device_id)
);
COMMENT ON TABLE engram.host_workspace IS 'Workspaces of a host application: its own key for each, with the one project and one device its calls use.';
COMMENT ON COLUMN engram.host_workspace.workspace_key IS 'Chosen by the host application. Compared exactly, case and spaces included.';

CREATE TABLE engram.host_principal (
  workspace_id   uuid NOT NULL REFERENCES engram.workspace (workspace_id),
  principal_key  text NOT NULL CHECK (pg_catalog.length(principal_key) BETWEEN 1 AND 400),
  principal_id   uuid NOT NULL,
  PRIMARY KEY (workspace_id, principal_key),
  UNIQUE (workspace_id, principal_id),
  FOREIGN KEY (workspace_id, principal_id) REFERENCES engram.principal (workspace_id, principal_id)
);
COMMENT ON TABLE engram.host_principal IS 'People of a host application, per workspace: its own key for each and the principal recorded as the actor.';
COMMENT ON COLUMN engram.host_principal.principal_key IS 'Chosen by the host application. Compared exactly, case and spaces included.';

ALTER TABLE engram.host_workspace  ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.host_workspace  FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.host_principal  ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.host_principal  FORCE ROW LEVEL SECURITY;
GRANT SELECT, INSERT, UPDATE ON engram.host_workspace, engram.host_principal TO pgengram_admin;
CREATE POLICY admin_all ON engram.host_workspace TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY admin_all ON engram.host_principal TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);

GRANT USAGE, CREATE ON SCHEMA engram_host TO pgengram_admin;
RESET ROLE;

-- ---------------------------------------------------------------------------
-- Functions for the host application, owned by the administration role.
-- ---------------------------------------------------------------------------

SET LOCAL ROLE pgengram_admin;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

CREATE FUNCTION engram_host.ensure_workspace(p_workspace_key text, p_workspace_title text)
RETURNS uuid
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  found_workspace_id uuid;
BEGIN
  IF p_workspace_key IS NULL OR pg_catalog.length(p_workspace_key) NOT BETWEEN 1 AND 400 THEN
    RAISE EXCEPTION 'pgengram: workspace key must be 1 to 400 characters' USING ERRCODE = 'PE006';
  END IF;
  IF p_workspace_title IS NULL OR pg_catalog.length(p_workspace_title) NOT BETWEEN 1 AND 300 THEN
    RAISE EXCEPTION 'pgengram: workspace title must be 1 to 300 characters' USING ERRCODE = 'PE006';
  END IF;

  SELECT hw.workspace_id INTO found_workspace_id FROM engram.host_workspace hw WHERE hw.workspace_key = p_workspace_key;
  IF FOUND THEN
    RETURN found_workspace_id;
  END IF;

  -- One creator at a time, for every key, because the first also creates the
  -- deployment. A table lock cannot collide with the host application's own
  -- advisory locks. Look again once it is held: another call may have won.
  LOCK TABLE engram.host_workspace IN SHARE ROW EXCLUSIVE MODE;
  SELECT hw.workspace_id INTO found_workspace_id FROM engram.host_workspace hw WHERE hw.workspace_key = p_workspace_key;
  IF FOUND THEN
    RETURN found_workspace_id;
  END IF;

  IF NOT EXISTS (SELECT 1 FROM engram.deployment) THEN
    PERFORM engram_admin.init_deployment('standard');
  END IF;
  -- Workspace names are unique and titles are not, so the name gets a suffix.
  found_workspace_id := engram_admin.create_workspace(
    pg_catalog.left(p_workspace_title, 160) || ' ' || pg_catalog.gen_random_uuid()::text, 'restricted');
  INSERT INTO engram.host_workspace (workspace_key, workspace_id, project_id, device_id)
  VALUES (p_workspace_key, found_workspace_id,
          engram_admin.create_project(found_workspace_id, 'host', p_workspace_title),
          engram_admin.register_device(found_workspace_id, 'host', false));
  RETURN found_workspace_id;
END $$;
COMMENT ON FUNCTION engram_host.ensure_workspace(text, text) IS 'The workspace for a host application''s key, created on first use as a restricted workspace with one project and one device. Creates the deployment, in standard mode, when there is none. The title is used only on creation. PE006 for a key outside 1 to 400 characters or a title outside 1 to 300.';

GRANT EXECUTE ON FUNCTION engram_host.ensure_workspace(text, text) TO pgengram_host;

RESET ROLE;

SET LOCAL ROLE pgengram_owner;
REVOKE CREATE ON SCHEMA engram_host FROM pgengram_admin;

RESET ROLE;
