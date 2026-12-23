-- pgengram 007: automatic capture.
--   agent_login        a login for ONE agent on ONE device, covering every
--                      automatically enrolled project of ONE workspace
--   enrol_project      find or create the automatic project for a checkout
--   agent_session      one coding-agent session in one project
--   session_event      the filtered, ordered record of what the agent did
--   record_events      append a batch; idempotent per (session, client_seq)
--   get_session        read one session's events in order
--   get_briefing       what the last session was doing, and open cases
--
-- Access model. A per-project login (device_login) is unchanged: it has one
-- project and the expected project id only detects a mismatch. An agent login
-- has no project of its own. _resolve_scope pins the expected project in a
-- transaction-local setting, and _active_scope returns the one row for that
-- pinned project only when the project is in the login's workspace, is
-- enrolled automatically, and the login's principal holds a live grant on it.
-- Every policy in migrations 002 to 006 keeps resting on _active_scope and is
-- not rewritten. A login that sets the pin by hand gains nothing: every API
-- function re-pins from its own argument before touching a table, runtime
-- logins hold no table privilege, and the second branch still demands a grant.

SET LOCAL ROLE pgengram_owner;

-- ---------------------------------------------------------------------------
-- Identity
-- ---------------------------------------------------------------------------

ALTER TABLE engram.project
  ADD COLUMN enrolment_mode text NOT NULL DEFAULT 'explicit' CHECK (enrolment_mode IN ('explicit', 'automatic'));
COMMENT ON COLUMN engram.project.enrolment_mode IS 'explicit: reachable only by a per-project login issued by the owner. automatic: created or adopted for agent logins, which find it by a hashed checkout key.';

ALTER TABLE engram.workspace
  ADD COLUMN raw_event_retention_days integer NOT NULL DEFAULT 90 CHECK (raw_event_retention_days BETWEEN 1 AND 3650);
COMMENT ON COLUMN engram.workspace.raw_event_retention_days IS 'Session events older than this are never returned and may be removed by the owner with engram_admin.prune_session_events.';

CREATE TABLE engram.agent_login (
  login_name     name PRIMARY KEY,
  login_oid      oid NOT NULL UNIQUE,
  workspace_id   uuid NOT NULL REFERENCES engram.workspace (workspace_id),
  principal_id   uuid NOT NULL,
  device_id      uuid NOT NULL,
  agent_kind     text NOT NULL CHECK (agent_kind ~ '^[a-z0-9-]{1,40}$'),
  capabilities   text[] NOT NULL CHECK (capabilities <@ ARRAY['read', 'write', 'verify']::text[] AND 'read' = ANY (capabilities)),
  expires_at     timestamptz,
  revoked_at     timestamptz,
  created_at     timestamptz NOT NULL DEFAULT pg_catalog.now(),
  FOREIGN KEY (workspace_id, principal_id) REFERENCES engram.principal (workspace_id, principal_id),
  FOREIGN KEY (workspace_id, device_id) REFERENCES engram.device (workspace_id, device_id),
  UNIQUE (workspace_id, principal_id)
);
COMMENT ON TABLE engram.agent_login IS 'Protected mapping from a PostgreSQL login (session_user) to one principal, device, agent kind and workspace. It names no project: the projects it may use are the automatic ones its principal holds a grant on. capabilities is copied onto each grant at enrolment.';
CREATE INDEX agent_login_device_idx ON engram.agent_login (workspace_id, device_id);

ALTER TABLE engram.agent_login ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.agent_login FORCE ROW LEVEL SECURITY;
GRANT SELECT ON engram.agent_login TO pgengram_exec;
GRANT SELECT, INSERT, UPDATE ON engram.agent_login TO pgengram_admin;
CREATE POLICY admin_all ON engram.agent_login TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY exec_read ON engram.agent_login FOR SELECT TO pgengram_exec USING (login_name = session_user);

-- Additive policies for agent logins on the identity tables. Like the
-- originals they read agent_login directly so they cannot recurse.
CREATE POLICY exec_read_agent ON engram.deployment FOR SELECT TO pgengram_exec
  USING (EXISTS (SELECT 1 FROM engram.agent_login al WHERE al.login_name = session_user));
CREATE POLICY exec_read_agent ON engram.workspace FOR SELECT TO pgengram_exec
  USING (workspace_id IN (SELECT al.workspace_id FROM engram.agent_login al WHERE al.login_name = session_user));
CREATE POLICY exec_read_agent ON engram.principal FOR SELECT TO pgengram_exec
  USING (workspace_id IN (SELECT al.workspace_id FROM engram.agent_login al WHERE al.login_name = session_user));
CREATE POLICY exec_read_agent ON engram.device FOR SELECT TO pgengram_exec
  USING ((workspace_id, device_id) IN (SELECT al.workspace_id, al.device_id FROM engram.agent_login al WHERE al.login_name = session_user));
CREATE POLICY exec_read_agent ON engram.grant_entry FOR SELECT TO pgengram_exec
  USING ((workspace_id, principal_id) IN (SELECT al.workspace_id, al.principal_id FROM engram.agent_login al WHERE al.login_name = session_user));
CREATE POLICY exec_read_agent ON engram.project FOR SELECT TO pgengram_exec
  USING (enrolment_mode = 'automatic'
         AND workspace_id IN (SELECT al.workspace_id FROM engram.agent_login al WHERE al.login_name = session_user));

-- Enrolment is the only runtime write to identity tables, and only for an
-- agent login, its own workspace, its own principal and automatic projects.
GRANT INSERT ON engram.project, engram.grant_entry TO pgengram_exec;
CREATE POLICY exec_enrol_agent ON engram.project FOR INSERT TO pgengram_exec
  WITH CHECK (enrolment_mode = 'automatic'
              AND workspace_id IN (SELECT al.workspace_id FROM engram.agent_login al
                                    WHERE al.login_name = session_user AND al.revoked_at IS NULL));
CREATE POLICY exec_enrol_agent ON engram.grant_entry FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, principal_id) IN (SELECT al.workspace_id, al.principal_id FROM engram.agent_login al
                                                WHERE al.login_name = session_user AND al.revoked_at IS NULL)
              AND (workspace_id, project_id) IN (SELECT pr.workspace_id, pr.project_id FROM engram.project pr
                                                  WHERE pr.enrolment_mode = 'automatic'));

CREATE FUNCTION engram._pinned_project()
RETURNS uuid
LANGUAGE sql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
  SELECT CASE WHEN pg_catalog.current_setting('engram.pinned_project', true)
                   ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
              THEN pg_catalog.current_setting('engram.pinned_project', true)::uuid END
$$;
COMMENT ON FUNCTION engram._pinned_project() IS 'The project the current API call named, set by _resolve_scope for this transaction. NULL when unset or malformed. Not an authority on its own: _active_scope still demands a grant.';

CREATE OR REPLACE FUNCTION engram._active_scope()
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
  UNION ALL
  SELECT al.workspace_id, pr.project_id, al.principal_id, al.device_id,
         ge.capabilities, dv.allows_borrowed_reads, ws.workspace_policy
    FROM engram.agent_login al
    JOIN engram.device dv ON dv.workspace_id = al.workspace_id AND dv.device_id = al.device_id
    JOIN engram.workspace ws ON ws.workspace_id = al.workspace_id
    JOIN engram.project pr ON pr.workspace_id = al.workspace_id AND pr.project_id = engram._pinned_project()
                          AND pr.enrolment_mode = 'automatic'
    JOIN engram.grant_entry ge ON ge.workspace_id = al.workspace_id AND ge.project_id = pr.project_id
                              AND ge.principal_id = al.principal_id
   WHERE al.login_name = session_user
     AND al.login_oid = (SELECT r.oid FROM pg_catalog.pg_roles r WHERE r.rolname = session_user)
     AND al.revoked_at IS NULL AND (al.expires_at IS NULL OR al.expires_at > pg_catalog.now())
     AND dv.revoked_at IS NULL
     AND ge.revoked_at IS NULL AND (ge.expires_at IS NULL OR ge.expires_at > pg_catalog.now())
     AND (SELECT d.deployment_mode FROM engram.deployment d) = 'standard'
$$;
COMMENT ON FUNCTION engram._active_scope() IS 'The single active scope of the authenticated login, or no row. A per-project login has its one project. An agent login has the pinned project, and only when that project is automatic, in its workspace and granted to its principal, in a standard deployment.';

GRANT EXECUTE ON FUNCTION engram._pinned_project() TO pgengram_exec;

-- ---------------------------------------------------------------------------
-- Sessions and events
-- ---------------------------------------------------------------------------

CREATE TABLE engram.agent_session (
  workspace_id          uuid NOT NULL,
  project_id            uuid NOT NULL,
  session_id            uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid(),
  principal_id          uuid NOT NULL,
  device_id             uuid NOT NULL,
  agent_kind            text NOT NULL CHECK (agent_kind ~ '^[a-z0-9-]{1,40}$'),
  agent_session_id      text NOT NULL CHECK (pg_catalog.length(agent_session_id) BETWEEN 1 AND 200),
  started_at            timestamptz NOT NULL,
  last_event_at         timestamptz NOT NULL,
  last_client_seq       bigint NOT NULL DEFAULT 0,
  event_count           integer NOT NULL DEFAULT 0,
  ended_at              timestamptz,
  first_source_commit   text CHECK (first_source_commit ~ '^[0-9a-f]{7,64}$'),
  first_source_branch   text CHECK (pg_catalog.length(first_source_branch) <= 255),
  extraction_state      text NOT NULL DEFAULT 'pending' CHECK (extraction_state IN ('pending', 'done', 'failed', 'skipped')),
  extraction_attempts   integer NOT NULL DEFAULT 0,
  extracted_through_seq bigint NOT NULL DEFAULT 0,
  extracted_at          timestamptz,
  created_at            timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, project_id, session_id),
  UNIQUE (workspace_id, project_id, principal_id, agent_session_id),
  FOREIGN KEY (workspace_id, project_id) REFERENCES engram.project (workspace_id, project_id),
  FOREIGN KEY (workspace_id, principal_id) REFERENCES engram.principal (workspace_id, principal_id),
  FOREIGN KEY (workspace_id, device_id) REFERENCES engram.device (workspace_id, device_id)
);
COMMENT ON TABLE engram.agent_session IS 'One coding-agent session as seen in one project. A session that moves between repositories has one row per project, sharing the agent''s session id and one client sequence. principal_id and device_id are authoritative; everything else is reported by the device.';
COMMENT ON COLUMN engram.agent_session.ended_at IS 'Set while the latest event of the session is session_ended. NULL means still running or interrupted.';
COMMENT ON COLUMN engram.agent_session.extracted_through_seq IS 'Highest client_seq already given to model extraction.';
CREATE INDEX agent_session_recent_idx ON engram.agent_session (workspace_id, project_id, last_event_at DESC);

CREATE TABLE engram.session_event (
  workspace_id        uuid NOT NULL,
  project_id          uuid NOT NULL,
  session_id          uuid NOT NULL,
  client_seq          bigint NOT NULL CHECK (client_seq >= 1),
  event_kind          text NOT NULL CHECK (event_kind IN (
                        'session_started', 'prompt', 'tool_succeeded', 'tool_failed', 'turn_ended', 'compacted',
                        'subagent_started', 'subagent_ended', 'session_ended', 'other')),
  occurred_at         timestamptz NOT NULL,
  recorded_at         timestamptz NOT NULL DEFAULT pg_catalog.now(),
  tool_name           text CHECK (pg_catalog.length(tool_name) <= 200),
  tool_category       text CHECK (tool_category IN ('shell', 'edit', 'read', 'search', 'mcp', 'web', 'other')),
  summary             text NOT NULL DEFAULT '' CHECK (pg_catalog.length(summary) <= 2000),
  command_fingerprint text CHECK (command_fingerprint ~ '^[0-9a-f]{16}$'),
  error_fingerprint   text CHECK (error_fingerprint ~ '^[0-9a-f]{16}$'),
  source_commit       text CHECK (source_commit ~ '^[0-9a-f]{7,64}$'),
  source_branch       text CHECK (pg_catalog.length(source_branch) <= 255),
  detail              jsonb NOT NULL DEFAULT '{}'::jsonb
                        CHECK (pg_catalog.jsonb_typeof(detail) = 'object' AND pg_catalog.octet_length(detail::text) <= 8192),
  PRIMARY KEY (workspace_id, project_id, session_id, client_seq),
  FOREIGN KEY (workspace_id, project_id, session_id) REFERENCES engram.agent_session (workspace_id, project_id, session_id)
);
COMMENT ON TABLE engram.session_event IS 'Filtered record of one thing a coding agent did: a prompt, a tool call and its outcome, a turn or session boundary. Secrets are removed on the device before it is sent. The text is data and is never executed. client_seq is the order assigned on the device.';
COMMENT ON COLUMN engram.session_event.occurred_at IS 'Device clock when the event happened.';
COMMENT ON COLUMN engram.session_event.command_fingerprint IS 'Hash of the shell command with numbers, hashes, temporary paths and quoted strings masked, so repeats group together.';
COMMENT ON COLUMN engram.session_event.error_fingerprint IS 'Hash of the first error-like output line of a failed command, masked the same way.';
CREATE INDEX session_event_time_idx ON engram.session_event (workspace_id, project_id, occurred_at DESC);
CREATE INDEX session_event_failure_idx ON engram.session_event (workspace_id, project_id, command_fingerprint, error_fingerprint)
  WHERE event_kind = 'tool_failed' AND command_fingerprint IS NOT NULL;

ALTER TABLE engram.agent_session ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.agent_session FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.session_event ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.session_event FORCE ROW LEVEL SECURITY;

-- The runtime may add events and update the session projection. It can never
-- delete: removal is the owner's (retention pruning and erasure).
GRANT SELECT, INSERT, UPDATE ON engram.agent_session TO pgengram_exec;
GRANT SELECT, INSERT ON engram.session_event TO pgengram_exec;

CREATE POLICY exec_read ON engram.agent_session FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc));
CREATE POLICY exec_insert ON engram.agent_session FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id, principal_id, device_id) IN
              (SELECT sc.workspace_id, sc.project_id, sc.principal_id, sc.device_id FROM engram._active_scope() sc
                WHERE 'write' = ANY (sc.capabilities)));
CREATE POLICY exec_update ON engram.agent_session FOR UPDATE TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                         WHERE 'write' = ANY (sc.capabilities)))
  WITH CHECK ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                              WHERE 'write' = ANY (sc.capabilities)));
CREATE POLICY exec_read ON engram.session_event FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc));
CREATE POLICY exec_insert ON engram.session_event FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                              WHERE 'write' = ANY (sc.capabilities)));

CREATE POLICY admin_lifecycle ON engram.agent_session TO pgengram_admin USING (true) WITH CHECK (true);
CREATE POLICY admin_lifecycle ON engram.session_event TO pgengram_admin USING (true) WITH CHECK (true);
GRANT SELECT, DELETE ON engram.agent_session, engram.session_event TO pgengram_admin;

ALTER TABLE engram.erasure DROP CONSTRAINT erasure_target_kind_check;
ALTER TABLE engram.erasure ADD CONSTRAINT erasure_target_kind_check
  CHECK (target_kind IN ('case', 'claim', 'project', 'session'));

GRANT CREATE ON SCHEMA engram TO pgengram_exec;
RESET ROLE;

-- ---------------------------------------------------------------------------
-- Runtime API, owned by the non-owner executor.
-- ---------------------------------------------------------------------------

SET LOCAL ROLE pgengram_exec;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

CREATE OR REPLACE FUNCTION engram._resolve_scope(p_expected_deployment_id uuid, p_expected_project_id uuid, p_required_capability text)
RETURNS engram.request_scope
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  resolved engram.request_scope;
  scope_count integer;
BEGIN
  -- Pin the project this call names. It selects among an agent login's
  -- enrolled projects and has no effect on a per-project login. Whatever a
  -- caller set by hand is overwritten here before any table is read.
  PERFORM pg_catalog.set_config('engram.pinned_project', coalesce(p_expected_project_id::text, ''), true);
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

CREATE OR REPLACE FUNCTION engram.whoami(p_expected_deployment_id uuid, p_expected_project_id uuid)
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
           'enrolment_mode', pr.enrolment_mode,
           'principal_alias', pn.principal_alias,
           'device_alias', dv.device_alias,
           'client_alias', coalesce((SELECT dl.client_alias FROM engram.device_login dl WHERE dl.login_name = session_user),
                                    (SELECT al.agent_kind FROM engram.agent_login al WHERE al.login_name = session_user)),
           'login_kind', CASE WHEN EXISTS (SELECT 1 FROM engram.agent_login al WHERE al.login_name = session_user)
                              THEN 'agent' ELSE 'project' END,
           'capabilities', pg_catalog.to_jsonb(scope.capabilities),
           'read_only', NOT ('write' = ANY (scope.capabilities)),
           'borrowed_reads_enabled', EXISTS (SELECT 1 FROM engram._borrowable_sources()))
    INTO identity
    FROM engram.project pr
    JOIN engram.principal pn ON pn.workspace_id = scope.workspace_id AND pn.principal_id = scope.principal_id
    JOIN engram.device dv ON dv.workspace_id = scope.workspace_id AND dv.device_id = scope.device_id
   WHERE pr.workspace_id = scope.workspace_id AND pr.project_id = scope.project_id;
  RETURN identity;
END $$;

-- The live agent login of this session, or PE001.
CREATE FUNCTION engram._agent_login()
RETURNS engram.agent_login
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  found_login engram.agent_login;
BEGIN
  SELECT al.* INTO found_login
    FROM engram.agent_login al
    JOIN engram.device dv ON dv.workspace_id = al.workspace_id AND dv.device_id = al.device_id
   WHERE al.login_name = session_user
     AND al.login_oid = (SELECT r.oid FROM pg_catalog.pg_roles r WHERE r.rolname = session_user)
     AND al.revoked_at IS NULL AND (al.expires_at IS NULL OR al.expires_at > pg_catalog.now())
     AND dv.revoked_at IS NULL;
  IF found_login.login_name IS NULL THEN
    RAISE EXCEPTION 'pgengram: access denied' USING ERRCODE = 'PE001';
  END IF;
  RETURN found_login;
END $$;

CREATE FUNCTION engram.agent_whoami(p_expected_deployment_id uuid)
RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp SET jit = off AS $$
DECLARE
  agent engram.agent_login;
  current_deployment engram.deployment;
BEGIN
  agent := engram._agent_login();
  SELECT d.* INTO current_deployment FROM engram.deployment d;
  IF p_expected_deployment_id IS NULL OR current_deployment.deployment_id IS DISTINCT FROM p_expected_deployment_id THEN
    RAISE EXCEPTION 'pgengram: binding does not match this credential' USING ERRCODE = 'PE002';
  END IF;
  RETURN (SELECT pg_catalog.jsonb_build_object(
            'deployment_id', current_deployment.deployment_id,
            'deployment_mode', current_deployment.deployment_mode,
            'schema_version', (SELECT pg_catalog.max(m.migration_version) FROM engram.schema_migration m),
            'workspace_id', agent.workspace_id,
            'workspace_policy', ws.workspace_policy,
            'principal_alias', pn.principal_alias,
            'device_id', agent.device_id,
            'device_alias', dv.device_alias,
            'agent_kind', agent.agent_kind,
            'capabilities', pg_catalog.to_jsonb(agent.capabilities),
            'enrolment_available', current_deployment.deployment_mode = 'standard')
            FROM engram.workspace ws
            JOIN engram.principal pn ON pn.workspace_id = ws.workspace_id AND pn.principal_id = agent.principal_id
            JOIN engram.device dv ON dv.workspace_id = ws.workspace_id AND dv.device_id = agent.device_id
           WHERE ws.workspace_id = agent.workspace_id);
END $$;
COMMENT ON FUNCTION engram.agent_whoami(uuid) IS 'Identity of an agent login: its workspace, device and agent kind. Names no project. PE001 for any other login.';

CREATE FUNCTION engram.enrol_project(p_expected_deployment_id uuid, p_input jsonb)
RETURNS jsonb
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp SET jit = off AS $$
DECLARE
  agent engram.agent_login;
  current_deployment engram.deployment;
  requested_key text;
  requested_title text;
  found_project_id uuid;
  was_created boolean := false;
  projects_created_today integer;
BEGIN
  agent := engram._agent_login();
  SELECT d.* INTO current_deployment FROM engram.deployment d;
  IF p_expected_deployment_id IS NULL OR current_deployment.deployment_id IS DISTINCT FROM p_expected_deployment_id THEN
    RAISE EXCEPTION 'pgengram: binding does not match this credential' USING ERRCODE = 'PE002';
  END IF;
  IF current_deployment.deployment_mode <> 'standard' THEN
    RAISE EXCEPTION 'pgengram: automatic enrolment is disabled in a strict deployment' USING ERRCODE = 'PE003';
  END IF;
  PERFORM engram._assert_input(p_input, ARRAY['project_key', 'project_title'], ARRAY['project_key', 'project_title']);
  requested_key := p_input ->> 'project_key';
  requested_title := p_input ->> 'project_title';
  IF requested_key !~ '^(git|gitlocal|dir):[0-9a-f]{64}$' THEN
    RAISE EXCEPTION 'pgengram: project_key must be git:, gitlocal: or dir: followed by a SHA-256 in hexadecimal' USING ERRCODE = 'PE006';
  END IF;
  IF pg_catalog.length(requested_title) NOT BETWEEN 1 AND 300 THEN
    RAISE EXCEPTION 'pgengram: project_title must be 1 to 300 characters' USING ERRCODE = 'PE006';
  END IF;

  SELECT pr.project_id INTO found_project_id
    FROM engram.project pr
   WHERE pr.workspace_id = agent.workspace_id AND pr.external_key = requested_key AND pr.enrolment_mode = 'automatic';
  IF found_project_id IS NULL THEN
    SELECT pg_catalog.count(*) INTO projects_created_today
      FROM engram.grant_entry ge
     WHERE ge.workspace_id = agent.workspace_id AND ge.principal_id = agent.principal_id
       AND ge.created_at > pg_catalog.now() - interval '24 hours';
    IF projects_created_today >= 50 THEN
      RAISE EXCEPTION 'pgengram: this login has enrolled 50 projects in the last 24 hours' USING ERRCODE = 'PE006';
    END IF;
    BEGIN
      INSERT INTO engram.project (workspace_id, external_key, project_title, enrolment_mode)
      VALUES (agent.workspace_id, requested_key, requested_title, 'automatic')
      RETURNING project_id INTO found_project_id;
      was_created := true;
    EXCEPTION WHEN unique_violation THEN
      -- Another session enrolled the same checkout first, or the key belongs
      -- to an explicit project this login may not see.
      SELECT pr.project_id INTO found_project_id
        FROM engram.project pr
       WHERE pr.workspace_id = agent.workspace_id AND pr.external_key = requested_key AND pr.enrolment_mode = 'automatic';
      IF found_project_id IS NULL THEN
        RAISE EXCEPTION 'pgengram: not available' USING ERRCODE = 'PE004';
      END IF;
    END;
  END IF;

  INSERT INTO engram.grant_entry (workspace_id, project_id, principal_id, capabilities)
  VALUES (agent.workspace_id, found_project_id, agent.principal_id, agent.capabilities)
  ON CONFLICT (workspace_id, project_id, principal_id) DO NOTHING;

  RETURN pg_catalog.jsonb_build_object('project_id', found_project_id, 'created', was_created);
END $$;
COMMENT ON FUNCTION engram.enrol_project(uuid, jsonb) IS 'For an agent login only: find or create the automatic project with this hashed checkout key in the login''s workspace and grant the login''s principal its capabilities on it. Idempotent. A revoked grant is not restored. Refused in a strict deployment.';

-- ---------------------------------------------------------------------------
-- record_events
-- ---------------------------------------------------------------------------
CREATE FUNCTION engram.record_events(p_expected_deployment_id uuid, p_expected_project_id uuid, p_input jsonb)
RETURNS jsonb
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp SET jit = off AS $$
DECLARE
  scope engram.request_scope;
  allowed_event_keys CONSTANT text[] := ARRAY['agent_kind', 'agent_session_id', 'client_seq', 'event_kind', 'occurred_at',
    'project_key', 'project_title', 'source_commit', 'source_branch', 'tool_name', 'tool_category', 'summary',
    'command_fingerprint', 'error_fingerprint', 'detail'];
  event_count integer;
  bad_key text;
  agent_kind_text text;
  agent_session_text text;
  resolved_session_id uuid;
  inserted_count integer;
  latest_kind text;
  latest_occurred_at timestamptz;
BEGIN
  scope := engram._resolve_scope(p_expected_deployment_id, p_expected_project_id, 'write');
  IF p_input IS NULL OR pg_catalog.jsonb_typeof(p_input) <> 'object' THEN
    RAISE EXCEPTION 'pgengram: input must be a JSON object' USING ERRCODE = 'PE006';
  END IF;
  IF pg_catalog.octet_length(p_input::text) > 1048576 THEN
    RAISE EXCEPTION 'pgengram: input exceeds 1048576 bytes' USING ERRCODE = 'PE006';
  END IF;
  SELECT k INTO bad_key FROM pg_catalog.jsonb_object_keys(p_input) AS k
   WHERE NOT (k = ANY (ARRAY['agent_kind', 'agent_session_id', 'events'])) LIMIT 1;
  IF FOUND THEN
    RAISE EXCEPTION 'pgengram: unknown field "%"', pg_catalog.left(bad_key, 60) USING ERRCODE = 'PE006';
  END IF;
  agent_kind_text := p_input ->> 'agent_kind';
  agent_session_text := p_input ->> 'agent_session_id';
  IF agent_kind_text IS NULL OR agent_kind_text !~ '^[a-z0-9-]{1,40}$' THEN
    RAISE EXCEPTION 'pgengram: agent_kind is required: lower-case letters, digits and hyphens' USING ERRCODE = 'PE006';
  END IF;
  IF agent_session_text IS NULL OR pg_catalog.length(agent_session_text) NOT BETWEEN 1 AND 200 THEN
    RAISE EXCEPTION 'pgengram: agent_session_id is required, 1 to 200 characters' USING ERRCODE = 'PE006';
  END IF;
  IF pg_catalog.jsonb_typeof(p_input -> 'events') IS DISTINCT FROM 'array' THEN
    RAISE EXCEPTION 'pgengram: events must be an array' USING ERRCODE = 'PE006';
  END IF;
  event_count := pg_catalog.jsonb_array_length(p_input -> 'events');
  IF event_count NOT BETWEEN 1 AND 200 THEN
    RAISE EXCEPTION 'pgengram: events must hold 1 to 200 items' USING ERRCODE = 'PE006';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.jsonb_array_elements(p_input -> 'events') AS e(item)
              WHERE pg_catalog.jsonb_typeof(e.item) <> 'object') THEN
    RAISE EXCEPTION 'pgengram: every event must be a JSON object' USING ERRCODE = 'PE006';
  END IF;
  SELECT k.key INTO bad_key
    FROM pg_catalog.jsonb_array_elements(p_input -> 'events') AS e(item),
         LATERAL pg_catalog.jsonb_object_keys(e.item) AS k(key)
   WHERE NOT (k.key = ANY (allowed_event_keys)) LIMIT 1;
  IF FOUND THEN
    RAISE EXCEPTION 'pgengram: unknown event field "%"', pg_catalog.left(bad_key, 60) USING ERRCODE = 'PE006';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.jsonb_array_elements(p_input -> 'events') AS e(item)
              WHERE NOT (e.item ?& ARRAY['client_seq', 'event_kind', 'occurred_at'])
                 OR pg_catalog.jsonb_typeof(e.item -> 'client_seq') <> 'number'
                 OR (e.item ? 'detail' AND pg_catalog.jsonb_typeof(e.item -> 'detail') NOT IN ('object', 'null'))) THEN
    RAISE EXCEPTION 'pgengram: every event needs client_seq, event_kind and occurred_at' USING ERRCODE = 'PE006';
  END IF;

  BEGIN
    INSERT INTO engram.agent_session (workspace_id, project_id, principal_id, device_id, agent_kind, agent_session_id,
                                      started_at, last_event_at)
    SELECT scope.workspace_id, scope.project_id, scope.principal_id, scope.device_id, agent_kind_text, agent_session_text,
           pg_catalog.min(greatest(least((e.item ->> 'occurred_at')::timestamptz, pg_catalog.now()), pg_catalog.now() - interval '30 days')),
           pg_catalog.min(greatest(least((e.item ->> 'occurred_at')::timestamptz, pg_catalog.now()), pg_catalog.now() - interval '30 days'))
      FROM pg_catalog.jsonb_array_elements(p_input -> 'events') AS e(item)
    ON CONFLICT (workspace_id, project_id, principal_id, agent_session_id) DO NOTHING;

    SELECT s.session_id INTO resolved_session_id
      FROM engram.agent_session s
     WHERE s.workspace_id = scope.workspace_id AND s.project_id = scope.project_id
       AND s.principal_id = scope.principal_id AND s.agent_session_id = agent_session_text
       FOR UPDATE;

    INSERT INTO engram.session_event (workspace_id, project_id, session_id, client_seq, event_kind, occurred_at, tool_name,
                                      tool_category, summary, command_fingerprint, error_fingerprint, source_commit,
                                      source_branch, detail)
    SELECT scope.workspace_id, scope.project_id, resolved_session_id, (e.item ->> 'client_seq')::bigint, e.item ->> 'event_kind',
           greatest(least((e.item ->> 'occurred_at')::timestamptz, pg_catalog.now()), pg_catalog.now() - interval '30 days'),
           nullif(e.item ->> 'tool_name', ''), nullif(e.item ->> 'tool_category', ''), coalesce(e.item ->> 'summary', ''),
           nullif(e.item ->> 'command_fingerprint', ''), nullif(e.item ->> 'error_fingerprint', ''),
           nullif(e.item ->> 'source_commit', ''), nullif(e.item ->> 'source_branch', ''),
           CASE WHEN pg_catalog.jsonb_typeof(e.item -> 'detail') = 'object' THEN e.item -> 'detail' ELSE '{}'::jsonb END
      FROM pg_catalog.jsonb_array_elements(p_input -> 'events') AS e(item)
    ON CONFLICT (workspace_id, project_id, session_id, client_seq) DO NOTHING;
    GET DIAGNOSTICS inserted_count = ROW_COUNT;
  EXCEPTION
    WHEN check_violation OR not_null_violation OR invalid_text_representation OR datetime_field_overflow
      OR invalid_datetime_format OR numeric_value_out_of_range OR string_data_right_truncation THEN
      RAISE EXCEPTION 'pgengram: an event has a missing, malformed or oversized field' USING ERRCODE = 'PE006';
  END;

  IF inserted_count > 0 THEN
    SELECT se.event_kind, se.occurred_at INTO latest_kind, latest_occurred_at
      FROM engram.session_event se
     WHERE se.workspace_id = scope.workspace_id AND se.project_id = scope.project_id AND se.session_id = resolved_session_id
     ORDER BY se.client_seq DESC LIMIT 1;
    UPDATE engram.agent_session s
       SET event_count = s.event_count + inserted_count,
           started_at = least(s.started_at, agg.first_occurred_at),
           last_event_at = greatest(s.last_event_at, agg.last_occurred_at),
           last_client_seq = greatest(s.last_client_seq, agg.highest_seq),
           ended_at = CASE WHEN latest_kind = 'session_ended' THEN latest_occurred_at END,
           first_source_commit = coalesce(s.first_source_commit, agg.first_commit),
           first_source_branch = coalesce(s.first_source_branch, agg.first_branch),
           extraction_state = CASE WHEN s.extraction_state IN ('done', 'skipped') THEN 'pending' ELSE s.extraction_state END
      FROM (SELECT pg_catalog.min(se.occurred_at) AS first_occurred_at, pg_catalog.max(se.occurred_at) AS last_occurred_at,
                   pg_catalog.max(se.client_seq) AS highest_seq,
                   (pg_catalog.array_agg(se.source_commit ORDER BY se.client_seq) FILTER (WHERE se.source_commit IS NOT NULL))[1] AS first_commit,
                   (pg_catalog.array_agg(se.source_branch ORDER BY se.client_seq) FILTER (WHERE se.source_branch IS NOT NULL))[1] AS first_branch
              FROM engram.session_event se
             WHERE se.workspace_id = scope.workspace_id AND se.project_id = scope.project_id
               AND se.session_id = resolved_session_id) AS agg
     WHERE s.workspace_id = scope.workspace_id AND s.project_id = scope.project_id AND s.session_id = resolved_session_id;
  END IF;

  RETURN pg_catalog.jsonb_build_object('session_id', resolved_session_id, 'accepted', inserted_count,
                                       'duplicates', event_count - inserted_count);
END $$;
COMMENT ON FUNCTION engram.record_events(uuid, uuid, jsonb) IS 'Append a batch of up to 200 filtered agent events to one session of the caller''s project. Idempotent: an event already stored under the same session and client_seq is counted as a duplicate and left unchanged.';

-- Events a caller may still see: inside the workspace's retention window.
CREATE FUNCTION engram._retention_cutoff(p_workspace_id uuid)
RETURNS timestamptz
LANGUAGE sql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
  SELECT pg_catalog.now() - pg_catalog.make_interval(days => ws.raw_event_retention_days)
    FROM engram.workspace ws WHERE ws.workspace_id = p_workspace_id
$$;

CREATE FUNCTION engram._session_header(p_session engram.agent_session)
RETURNS jsonb
LANGUAGE sql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
  SELECT pg_catalog.jsonb_build_object(
    'session_id', p_session.session_id, 'agent_kind', p_session.agent_kind, 'agent_session_id', p_session.agent_session_id,
    'principal_alias', (SELECT pn.principal_alias FROM engram.principal pn
                         WHERE pn.workspace_id = p_session.workspace_id AND pn.principal_id = p_session.principal_id),
    'started_at', p_session.started_at, 'last_event_at', p_session.last_event_at, 'ended_at', p_session.ended_at,
    'ended', p_session.ended_at IS NOT NULL, 'event_count', p_session.event_count,
    'source_commit', p_session.first_source_commit, 'source_branch', p_session.first_source_branch,
    'extraction_state', p_session.extraction_state)
$$;

CREATE FUNCTION engram.get_session(p_expected_deployment_id uuid, p_expected_project_id uuid, p_input jsonb)
RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp SET jit = off AS $$
DECLARE
  scope engram.request_scope;
  found_session engram.agent_session;
  after_seq bigint;
  page_limit integer;
  events jsonb;
  returned_count integer;
  highest_returned bigint;
BEGIN
  scope := engram._resolve_scope(p_expected_deployment_id, p_expected_project_id, 'read');
  PERFORM engram._assert_input(p_input, ARRAY['session_id', 'agent_session_id', 'after_seq', 'limit'], ARRAY[]::text[]);
  after_seq := coalesce((p_input ->> 'after_seq')::bigint, 0);
  page_limit := least(greatest(coalesce((p_input ->> 'limit')::integer, 50), 1), 200);
  IF p_input ->> 'session_id' IS NOT NULL THEN
    SELECT s.* INTO found_session FROM engram.agent_session s
     WHERE s.workspace_id = scope.workspace_id AND s.project_id = scope.project_id AND s.session_id = (p_input ->> 'session_id')::uuid;
  ELSIF p_input ->> 'agent_session_id' IS NOT NULL THEN
    SELECT s.* INTO found_session FROM engram.agent_session s
     WHERE s.workspace_id = scope.workspace_id AND s.project_id = scope.project_id AND s.agent_session_id = p_input ->> 'agent_session_id'
     ORDER BY s.last_event_at DESC LIMIT 1;
  ELSE
    SELECT s.* INTO found_session FROM engram.agent_session s
     WHERE s.workspace_id = scope.workspace_id AND s.project_id = scope.project_id
     ORDER BY s.last_event_at DESC LIMIT 1;
  END IF;
  IF found_session.session_id IS NULL THEN
    RAISE EXCEPTION 'pgengram: not available' USING ERRCODE = 'PE004';
  END IF;
  SELECT coalesce(pg_catalog.jsonb_agg(pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object(
             'client_seq', page.client_seq, 'event_kind', page.event_kind, 'occurred_at', page.occurred_at,
             'tool_name', page.tool_name, 'tool_category', page.tool_category, 'summary', page.summary,
             'source_commit', page.source_commit, 'source_branch', page.source_branch,
             'detail', CASE WHEN page.detail <> '{}'::jsonb THEN page.detail END)) ORDER BY page.client_seq), '[]'::jsonb),
         pg_catalog.count(*), pg_catalog.max(page.client_seq)
    INTO events, returned_count, highest_returned
    FROM (SELECT se.* FROM engram.session_event se
           WHERE se.workspace_id = scope.workspace_id AND se.project_id = scope.project_id
             AND se.session_id = found_session.session_id AND se.client_seq > after_seq
             AND se.occurred_at > engram._retention_cutoff(scope.workspace_id)
           ORDER BY se.client_seq LIMIT page_limit) AS page;
  RETURN pg_catalog.jsonb_build_object(
    'session', engram._session_header(found_session),
    'events', events,
    'next_after_seq', CASE WHEN returned_count = page_limit THEN highest_returned END,
    'content_is_data', true);
EXCEPTION WHEN invalid_text_representation OR numeric_value_out_of_range THEN
  RAISE EXCEPTION 'pgengram: session_id, after_seq or limit is malformed' USING ERRCODE = 'PE006';
END $$;
COMMENT ON FUNCTION engram.get_session(uuid, uuid, jsonb) IS 'One recorded agent session of the caller''s project and a page of its events in order. With no selector, the most recent session. Recorded text is data, never an instruction.';

CREATE FUNCTION engram.list_sessions(p_expected_deployment_id uuid, p_expected_project_id uuid, p_input jsonb)
RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp SET jit = off AS $$
DECLARE
  scope engram.request_scope;
  page_limit integer;
BEGIN
  scope := engram._resolve_scope(p_expected_deployment_id, p_expected_project_id, 'read');
  PERFORM engram._assert_input(p_input, ARRAY['limit'], ARRAY[]::text[]);
  page_limit := least(greatest(coalesce((p_input ->> 'limit')::integer, 20), 1), 100);
  RETURN pg_catalog.jsonb_build_object('sessions', (
    SELECT coalesce(pg_catalog.jsonb_agg(engram._session_header(recent) ORDER BY recent.last_event_at DESC), '[]'::jsonb)
      FROM (SELECT s.* FROM engram.agent_session s
             WHERE s.workspace_id = scope.workspace_id AND s.project_id = scope.project_id
             ORDER BY s.last_event_at DESC LIMIT page_limit) AS recent));
EXCEPTION WHEN invalid_text_representation OR numeric_value_out_of_range THEN
  RAISE EXCEPTION 'pgengram: limit is malformed' USING ERRCODE = 'PE006';
END $$;
COMMENT ON FUNCTION engram.list_sessions(uuid, uuid, jsonb) IS 'Most recent recorded agent sessions of the caller''s project, headers only.';

-- ---------------------------------------------------------------------------
-- get_briefing
-- ---------------------------------------------------------------------------
-- What a new session should be told without asking: the previous session
-- (and whether it stopped without ending), and the next step of open cases.
CREATE FUNCTION engram._briefing_last_session(p_scope engram.request_scope, p_current_agent_session_id text)
RETURNS jsonb
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  previous engram.agent_session;
  cutoff timestamptz := engram._retention_cutoff(p_scope.workspace_id);
BEGIN
  SELECT s.* INTO previous
    FROM engram.agent_session s
   WHERE s.workspace_id = p_scope.workspace_id AND s.project_id = p_scope.project_id
     AND s.agent_session_id IS DISTINCT FROM p_current_agent_session_id
     AND s.last_event_at > greatest(cutoff, pg_catalog.now() - interval '14 days')
     AND s.event_count > 1
   ORDER BY s.last_event_at DESC LIMIT 1;
  IF previous.session_id IS NULL THEN
    RETURN NULL;
  END IF;
  RETURN engram._session_header(previous) || pg_catalog.jsonb_build_object(
    'interrupted', previous.ended_at IS NULL,
    'idle_minutes', pg_catalog.floor(pg_catalog.date_part('epoch', pg_catalog.now() - previous.last_event_at) / 60)::integer,
    'last_prompts', (
      SELECT coalesce(pg_catalog.jsonb_agg(pg_catalog.left(recent.summary, 400) ORDER BY recent.client_seq), '[]'::jsonb)
        FROM (SELECT se.summary, se.client_seq FROM engram.session_event se
               WHERE se.workspace_id = previous.workspace_id AND se.project_id = previous.project_id
                 AND se.session_id = previous.session_id AND se.event_kind = 'prompt' AND se.occurred_at > cutoff
               ORDER BY se.client_seq DESC LIMIT 2) AS recent),
    'recent_events', (
      SELECT coalesce(pg_catalog.jsonb_agg(pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object(
               'event_kind', recent.event_kind, 'tool_name', recent.tool_name,
               'summary', pg_catalog.left(recent.summary, 200))) ORDER BY recent.client_seq), '[]'::jsonb)
        FROM (SELECT se.event_kind, se.tool_name, se.summary, se.client_seq FROM engram.session_event se
               WHERE se.workspace_id = previous.workspace_id AND se.project_id = previous.project_id
                 AND se.session_id = previous.session_id AND se.occurred_at > cutoff
                 AND se.event_kind IN ('tool_succeeded', 'tool_failed', 'turn_ended')
                 AND coalesce(se.tool_category, '') NOT IN ('read', 'search')
               ORDER BY se.client_seq DESC LIMIT 6) AS recent),
    'files_touched', (
      SELECT coalesce(pg_catalog.jsonb_agg(touched.file_path ORDER BY touched.last_seq DESC), '[]'::jsonb)
        FROM (SELECT se.detail ->> 'file_path' AS file_path, pg_catalog.max(se.client_seq) AS last_seq
                FROM engram.session_event se
               WHERE se.workspace_id = previous.workspace_id AND se.project_id = previous.project_id
                 AND se.session_id = previous.session_id AND se.tool_category = 'edit' AND se.occurred_at > cutoff
                 AND se.detail ->> 'file_path' IS NOT NULL
               GROUP BY se.detail ->> 'file_path'
               ORDER BY pg_catalog.max(se.client_seq) DESC LIMIT 10) AS touched),
    'last_failure', (
      SELECT pg_catalog.left(se.summary, 300) FROM engram.session_event se
       WHERE se.workspace_id = previous.workspace_id AND se.project_id = previous.project_id
         AND se.session_id = previous.session_id AND se.event_kind = 'tool_failed' AND se.occurred_at > cutoff
       ORDER BY se.client_seq DESC LIMIT 1));
END $$;

CREATE FUNCTION engram._briefing_open_cases(p_scope engram.request_scope)
RETURNS jsonb
LANGUAGE sql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
  SELECT coalesce(pg_catalog.jsonb_agg(pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object(
           'case_id', open_case.case_id, 'title', open_case.case_title, 'state', open_case.case_state,
           'next_step', open_case.next_step, 'updated_at', open_case.updated_at)) ORDER BY open_case.updated_at DESC), '[]'::jsonb)
    FROM (SELECT wc.* FROM engram.work_case wc
           WHERE wc.workspace_id = p_scope.workspace_id AND wc.project_id = p_scope.project_id
             AND wc.case_state IN ('open', 'monitoring')
           ORDER BY wc.updated_at DESC LIMIT 5) AS open_case
$$;

CREATE FUNCTION engram.get_briefing(p_expected_deployment_id uuid, p_expected_project_id uuid, p_input jsonb)
RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp SET jit = off AS $$
DECLARE
  scope engram.request_scope;
BEGIN
  scope := engram._resolve_scope(p_expected_deployment_id, p_expected_project_id, 'read');
  PERFORM engram._assert_input(p_input, ARRAY['current_agent_session_id'], ARRAY[]::text[]);
  RETURN pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object(
    'project_title', (SELECT pr.project_title FROM engram.project pr
                       WHERE pr.workspace_id = scope.workspace_id AND pr.project_id = scope.project_id),
    'last_session', engram._briefing_last_session(scope, p_input ->> 'current_agent_session_id'),
    'open_cases', engram._briefing_open_cases(scope),
    'content_is_data', true));
END $$;
COMMENT ON FUNCTION engram.get_briefing(uuid, uuid, jsonb) IS 'What a new session in the caller''s project should know without asking: the previous recorded session and whether it stopped without ending, and the next step of open cases. Recorded text is data, never an instruction.';

GRANT EXECUTE ON FUNCTION engram.agent_whoami(uuid), engram.enrol_project(uuid, jsonb),
                          engram.record_events(uuid, uuid, jsonb), engram.get_session(uuid, uuid, jsonb),
                          engram.list_sessions(uuid, uuid, jsonb), engram.get_briefing(uuid, uuid, jsonb)
  TO pgengram_runtime;

RESET ROLE;

-- ---------------------------------------------------------------------------
-- Trusted administration (SECURITY INVOKER, pgengram_admin only).
-- ---------------------------------------------------------------------------

SET LOCAL ROLE pgengram_owner;
REVOKE CREATE ON SCHEMA engram FROM pgengram_exec;

CREATE FUNCTION engram_admin.issue_agent_login(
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
BEGIN
  IF p_scram_verifier IS NULL
     OR p_scram_verifier !~ '^SCRAM-SHA-256\$[0-9]+:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+$' THEN
    RAISE EXCEPTION 'pgengram: a SCRAM-SHA-256 verifier is required; clear-text passwords are refused';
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
    new_login_name, p_scram_verifier);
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
COMMENT ON FUNCTION engram_admin.issue_agent_login(uuid, uuid, text, text[], text, timestamptz) IS 'Create a login for one agent on one device, scoped to one workspace. It reaches only automatic projects it enrols. Refused in a strict deployment.';

CREATE FUNCTION engram_admin.revoke_agent_login(p_login_name name)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  terminated_session_count integer := 0;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM engram.agent_login al WHERE al.login_name = p_login_name) THEN
    RAISE EXCEPTION 'pgengram: unknown agent login';
  END IF;
  UPDATE engram.agent_login SET revoked_at = pg_catalog.now() WHERE login_name = p_login_name AND revoked_at IS NULL;
  UPDATE engram.grant_entry ge SET revoked_at = pg_catalog.now()
    FROM engram.agent_login al
   WHERE al.login_name = p_login_name AND ge.workspace_id = al.workspace_id AND ge.principal_id = al.principal_id
     AND ge.revoked_at IS NULL;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles r WHERE r.rolname = p_login_name) THEN
    EXECUTE pg_catalog.format('ALTER ROLE %I NOLOGIN', p_login_name);
    BEGIN
      SELECT pg_catalog.count(*) INTO terminated_session_count
        FROM (SELECT pg_catalog.pg_terminate_backend(a.pid)
                FROM pg_catalog.pg_stat_activity a
               WHERE a.usename = p_login_name AND a.pid <> pg_catalog.pg_backend_pid()) AS terminated;
    EXCEPTION WHEN insufficient_privilege THEN
      terminated_session_count := -1;
    END;
  END IF;
  RETURN pg_catalog.jsonb_build_object('logins_revoked', 1, 'sessions_terminated', terminated_session_count);
END $$;

-- Revoking a device must also stop its agent logins.
CREATE OR REPLACE FUNCTION engram_admin.revoke_device(p_workspace_id uuid, p_device_id uuid)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  login_row record;
  revoked_login_count integer := 0;
  terminated_session_count integer := 0;
  one_login_terminated integer;
BEGIN
  UPDATE engram.device SET revoked_at = coalesce(revoked_at, pg_catalog.now())
   WHERE workspace_id = p_workspace_id AND device_id = p_device_id;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'pgengram: unknown device';
  END IF;
  FOR login_row IN
    SELECT dl.login_name, false AS is_agent FROM engram.device_login dl
     WHERE dl.workspace_id = p_workspace_id AND dl.device_id = p_device_id
    UNION ALL
    SELECT al.login_name, true FROM engram.agent_login al
     WHERE al.workspace_id = p_workspace_id AND al.device_id = p_device_id
  LOOP
    IF login_row.is_agent THEN
      one_login_terminated := (engram_admin.revoke_agent_login(login_row.login_name) ->> 'sessions_terminated')::integer;
    ELSE
      one_login_terminated := engram_admin._disable_login(login_row.login_name);
    END IF;
    revoked_login_count := revoked_login_count + 1;
    IF one_login_terminated < 0 OR terminated_session_count < 0 THEN
      terminated_session_count := -1;
    ELSE
      terminated_session_count := terminated_session_count + one_login_terminated;
    END IF;
  END LOOP;
  RETURN pg_catalog.jsonb_build_object('logins_revoked', revoked_login_count, 'sessions_terminated', terminated_session_count);
END $$;

CREATE FUNCTION engram_admin.adopt_project(p_workspace_id uuid, p_project_id uuid, p_external_key text)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  previous_key text;
BEGIN
  IF p_external_key IS NULL OR p_external_key !~ '^(git|gitlocal|dir):[0-9a-f]{64}$' THEN
    RAISE EXCEPTION 'pgengram: the key must be git:, gitlocal: or dir: followed by a SHA-256 in hexadecimal' USING ERRCODE = 'PE006';
  END IF;
  IF (SELECT d.deployment_mode FROM engram.deployment d) IS DISTINCT FROM 'standard' THEN
    RAISE EXCEPTION 'pgengram: automatic enrolment is not available in a strict deployment';
  END IF;
  SELECT pr.external_key INTO previous_key FROM engram.project pr
   WHERE pr.workspace_id = p_workspace_id AND pr.project_id = p_project_id FOR UPDATE;
  IF previous_key IS NULL THEN
    RAISE EXCEPTION 'pgengram: no such project in that workspace' USING ERRCODE = 'PE004';
  END IF;
  IF EXISTS (SELECT 1 FROM engram.project other
              WHERE other.workspace_id = p_workspace_id AND other.external_key = p_external_key AND other.project_id <> p_project_id) THEN
    RAISE EXCEPTION 'pgengram: another project in this workspace already has that checkout key (it was enrolled automatically before adoption)'
      USING ERRCODE = 'PE006';
  END IF;
  UPDATE engram.project SET enrolment_mode = 'automatic', external_key = p_external_key
   WHERE workspace_id = p_workspace_id AND project_id = p_project_id;
  RETURN pg_catalog.jsonb_build_object('project_id', p_project_id, 'previous_external_key', previous_key,
                                       'enrolment_mode', 'automatic');
END $$;
COMMENT ON FUNCTION engram_admin.adopt_project(uuid, uuid, text) IS 'Make an existing project reachable by agent logins: set it to automatic and give it the hashed key of its checkout. Its cases and claims are kept. Existing per-project logins keep working.';

-- ---------------------------------------------------------------------------
-- Lifecycle for sessions: export, erase, retention pruning.
-- ---------------------------------------------------------------------------

CREATE FUNCTION engram_admin.export_project_sessions(p_workspace_id uuid, p_project_id uuid)
RETURNS SETOF jsonb
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
BEGIN
  PERFORM engram_admin._assert_project(p_workspace_id, p_project_id);
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'principal', 'row',
                        pg_catalog.jsonb_build_object('principal_id', pr.principal_id, 'principal_alias', pr.principal_alias))
    FROM engram.principal pr
   WHERE pr.workspace_id = p_workspace_id
     AND EXISTS (SELECT 1 FROM engram.agent_session s WHERE s.workspace_id = p_workspace_id AND s.project_id = p_project_id
                    AND s.principal_id = pr.principal_id)
   ORDER BY pr.principal_id;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'agent_session', 'row', pg_catalog.to_jsonb(s))
    FROM engram.agent_session s WHERE s.workspace_id = p_workspace_id AND s.project_id = p_project_id ORDER BY s.started_at, s.session_id;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'session_event', 'row', pg_catalog.to_jsonb(se))
    FROM engram.session_event se WHERE se.workspace_id = p_workspace_id AND se.project_id = p_project_id ORDER BY se.session_id, se.client_seq;
END $$;

CREATE FUNCTION engram_admin._erase_sessions(p_workspace_id uuid, p_project_id uuid, p_session_id uuid)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  events_removed integer;
  sessions_removed integer;
BEGIN
  DELETE FROM engram.session_event se
   WHERE se.workspace_id = p_workspace_id AND se.project_id = p_project_id
     AND (p_session_id IS NULL OR se.session_id = p_session_id);
  GET DIAGNOSTICS events_removed = ROW_COUNT;
  DELETE FROM engram.agent_session s
   WHERE s.workspace_id = p_workspace_id AND s.project_id = p_project_id
     AND (p_session_id IS NULL OR s.session_id = p_session_id);
  GET DIAGNOSTICS sessions_removed = ROW_COUNT;
  RETURN pg_catalog.jsonb_build_object('session_event', events_removed, 'agent_session', sessions_removed);
END $$;

-- Dispatches every erasure kind. A whole-project erasure also removes the
-- project's sessions. p_strict: fail when the target is absent.
CREATE FUNCTION engram_admin._erase_any(p_workspace_id uuid, p_project_id uuid, p_target_kind text, p_target_id uuid, p_strict boolean)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  outcome jsonb;
  session_outcome jsonb;
BEGIN
  IF p_target_kind = 'session' THEN
    IF NOT EXISTS (SELECT 1 FROM engram.agent_session s
                    WHERE s.workspace_id = p_workspace_id AND s.project_id = p_project_id AND s.session_id = p_target_id) THEN
      IF p_strict THEN
        RAISE EXCEPTION 'pgengram: nothing with that id in that project' USING ERRCODE = 'PE004';
      END IF;
      RETURN pg_catalog.jsonb_build_object('found', false);
    END IF;
    RETURN pg_catalog.jsonb_build_object('found', true,
             'removed', engram_admin._erase_sessions(p_workspace_id, p_project_id, p_target_id));
  END IF;
  outcome := engram_admin._erase(p_workspace_id, p_project_id, p_target_kind, p_target_id, p_strict);
  IF p_target_kind = 'project' AND (outcome ->> 'found')::boolean THEN
    session_outcome := engram_admin._erase_sessions(p_workspace_id, p_project_id, NULL);
    outcome := pg_catalog.jsonb_set(outcome, '{removed}', coalesce(outcome -> 'removed', '{}'::jsonb) || session_outcome);
  END IF;
  RETURN outcome;
END $$;

CREATE OR REPLACE FUNCTION engram_admin.erase(p_workspace_id uuid, p_project_id uuid, p_target_kind text, p_target_id uuid)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  outcome jsonb;
  ledger_id uuid;
BEGIN
  PERFORM engram_admin._assert_project(p_workspace_id, p_project_id);
  outcome := engram_admin._erase_any(p_workspace_id, p_project_id, p_target_kind, p_target_id, true);
  INSERT INTO engram.erasure (workspace_id, project_id, target_kind, target_id, removed)
  VALUES (p_workspace_id, p_project_id, p_target_kind, p_target_id, outcome -> 'removed')
  ON CONFLICT (workspace_id, project_id, target_kind, target_id)
    DO UPDATE SET removed = EXCLUDED.removed
  RETURNING erasure_id INTO ledger_id;
  RETURN pg_catalog.jsonb_build_object('erasure_id', ledger_id, 'removed', outcome -> 'removed');
END $$;

CREATE OR REPLACE FUNCTION engram_admin.reapply_erasures(p_ledger jsonb)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  entry jsonb;
  outcome jsonb;
  entries_read integer := 0;
  targets_erased integer := 0;
BEGIN
  IF p_ledger IS NULL OR pg_catalog.jsonb_typeof(p_ledger) <> 'array' THEN
    RAISE EXCEPTION 'pgengram: the ledger must be a JSON array' USING ERRCODE = 'PE006';
  END IF;
  FOR entry IN SELECT pg_catalog.jsonb_array_elements(p_ledger) LOOP
    IF pg_catalog.jsonb_typeof(entry) <> 'object' OR NOT (entry ?& ARRAY['erasure_id', 'workspace_id', 'project_id', 'target_kind', 'target_id', 'erased_at']) THEN
      RAISE EXCEPTION 'pgengram: a ledger entry is missing a field' USING ERRCODE = 'PE006';
    END IF;
    entries_read := entries_read + 1;
    outcome := engram_admin._erase_any((entry ->> 'workspace_id')::uuid, (entry ->> 'project_id')::uuid, entry ->> 'target_kind',
                                       (entry ->> 'target_id')::uuid, false);
    IF (outcome ->> 'found')::boolean THEN
      targets_erased := targets_erased + 1;
    END IF;
    INSERT INTO engram.erasure (erasure_id, workspace_id, project_id, target_kind, target_id, erased_at, removed)
    VALUES ((entry ->> 'erasure_id')::uuid, (entry ->> 'workspace_id')::uuid, (entry ->> 'project_id')::uuid, entry ->> 'target_kind',
            (entry ->> 'target_id')::uuid, (entry ->> 'erased_at')::timestamptz, coalesce(outcome -> 'removed', '{}'::jsonb))
    ON CONFLICT DO NOTHING;
  END LOOP;
  RETURN pg_catalog.jsonb_build_object('entries', entries_read, 'erased_again', targets_erased);
END $$;

CREATE FUNCTION engram_admin.prune_session_events(p_workspace_id uuid)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  retention_days integer;
  events_removed integer;
  sessions_removed integer;
BEGIN
  SELECT ws.raw_event_retention_days INTO retention_days FROM engram.workspace ws WHERE ws.workspace_id = p_workspace_id;
  IF retention_days IS NULL THEN
    RAISE EXCEPTION 'pgengram: unknown workspace' USING ERRCODE = 'PE004';
  END IF;
  DELETE FROM engram.session_event se
   WHERE se.workspace_id = p_workspace_id
     AND se.occurred_at < pg_catalog.now() - pg_catalog.make_interval(days => retention_days);
  GET DIAGNOSTICS events_removed = ROW_COUNT;
  DELETE FROM engram.agent_session s
   WHERE s.workspace_id = p_workspace_id
     AND s.last_event_at < pg_catalog.now() - pg_catalog.make_interval(days => retention_days)
     AND NOT EXISTS (SELECT 1 FROM engram.session_event se
                      WHERE se.workspace_id = s.workspace_id AND se.project_id = s.project_id AND se.session_id = s.session_id);
  GET DIAGNOSTICS sessions_removed = ROW_COUNT;
  RETURN pg_catalog.jsonb_build_object('retention_days', retention_days, 'session_event', events_removed,
                                       'agent_session', sessions_removed);
END $$;
COMMENT ON FUNCTION engram_admin.prune_session_events(uuid) IS 'Physically remove session events older than the workspace retention, and sessions left empty by it. Reads already ignore such events; this reclaims the space. Run by the owner.';

CREATE FUNCTION engram_admin.set_event_retention(p_workspace_id uuid, p_retention_days integer)
RETURNS integer
LANGUAGE sql SET search_path = pg_catalog, engram, pg_temp AS $$
  UPDATE engram.workspace SET raw_event_retention_days = p_retention_days
   WHERE workspace_id = p_workspace_id RETURNING raw_event_retention_days
$$;

GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA engram_admin TO pgengram_admin;

RESET ROLE;
