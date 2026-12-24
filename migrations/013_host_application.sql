-- pgengram 013: workspaces for a host application.
--   engram_host.ensure_workspace   find or create the workspace for a key
--   engram_host.call               one operation on behalf of a stated person
--   engram_host.erase              remove one case or claim of a workspace
--   engram_host.export             every stored record of a workspace
--
-- A host application keeps pgengram inside its own database and decides who
-- its people are. It names a workspace by a key of its own choosing. Its
-- login is a member of pgengram_host, which can execute the functions in
-- engram_host and nothing else: it holds no right on any table, on engram or
-- on engram_admin. The functions run as pgengram_admin, because setting up a
-- workspace or a person is administration. No device or agent login can call
-- them.
--
-- pgengram_host is trusted to state which workspace and person a call is for.
-- Never grant it to a login that a person or an agent uses directly.
--
-- The operations themselves are unchanged and still run as pgengram_exec under
-- the row policies. call states the scope as a row of engram.host_scope, which
-- only pgengram_admin can write, and the new branch of _active_scope accepts
-- that row in the transaction that wrote it and nowhere else.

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

-- No foreign keys: call takes every value from host_workspace and
-- host_principal, and the row is gone before the call returns.
CREATE TABLE engram.host_scope (
  backend_pid        integer NOT NULL,
  transaction_id     xid8 NOT NULL,
  server_started_at  timestamptz NOT NULL,
  workspace_id       uuid NOT NULL,
  project_id         uuid NOT NULL,
  principal_id       uuid NOT NULL,
  device_id          uuid NOT NULL,
  PRIMARY KEY (backend_pid, transaction_id, server_started_at)
);
COMMENT ON TABLE engram.host_scope IS 'The scope of a host application''s call while it runs. engram_host.call writes the row and deletes it before returning, so no committed row is ever expected. Three conditions together tie a row to one transaction: transaction_id is a 64-bit id that a server never gives out twice; server_started_at rejects a row that a restore or a restart carried to where the same id could be given out again; backend_pid keeps the row to the session that wrote it. All three must match.';
COMMENT ON COLUMN engram.host_scope.transaction_id IS 'The top-level transaction, also when the call runs inside a savepoint.';
COMMENT ON COLUMN engram.host_scope.server_started_at IS 'pg_postmaster_start_time(). The start time of the session would be hidden from pgengram_exec, which reads this row.';

ALTER TABLE engram.host_scope      ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.host_scope      FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.host_workspace  ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.host_workspace  FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.host_principal  ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.host_principal  FORCE ROW LEVEL SECURITY;
GRANT SELECT, INSERT, UPDATE ON engram.host_workspace, engram.host_principal TO pgengram_admin;
CREATE POLICY admin_all ON engram.host_workspace TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY admin_all ON engram.host_principal TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);

-- The executor reads its own transaction's row and can never write one.
GRANT SELECT, INSERT, DELETE ON engram.host_scope TO pgengram_admin;
GRANT SELECT ON engram.host_scope TO pgengram_exec;
CREATE POLICY admin_all ON engram.host_scope TO pgengram_admin, pgengram_owner USING (true) WITH CHECK (true);
CREATE POLICY exec_read ON engram.host_scope FOR SELECT TO pgengram_exec
  USING (backend_pid = pg_catalog.pg_backend_pid()
         AND transaction_id = pg_catalog.pg_current_xact_id_if_assigned()
         AND server_started_at = pg_catalog.pg_postmaster_start_time());

-- The row of the running call, or a row of NULLs. The policies below call this
-- for every login. Reading host_scope in each of them had PostgreSQL plan that
-- subquery again and again, which cost a device login's reads about a tenth of
-- their time. It runs with the rights of its caller, under the policy above.
CREATE FUNCTION engram._host_scope() RETURNS engram.host_scope
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  found_scope engram.host_scope;
BEGIN
  -- Writing the row gave the transaction an id, so without one there is no row.
  IF pg_catalog.pg_current_xact_id_if_assigned() IS NOT NULL THEN
    SELECT hs.* INTO found_scope FROM engram.host_scope hs;
  END IF;
  RETURN found_scope;
END $$;
COMMENT ON FUNCTION engram._host_scope() IS 'The scope of the host application''s call that is running in this transaction, or NULLs. The three conditions are in the policy of host_scope.';
GRANT EXECUTE ON FUNCTION engram._host_scope() TO pgengram_exec;

-- The identity tables, as 001 opens them to a device login. Without a running
-- call every comparison is with NULL, and no row is opened.
CREATE POLICY exec_read_host ON engram.deployment FOR SELECT TO pgengram_exec
  USING ((engram._host_scope()).workspace_id IS NOT NULL);
CREATE POLICY exec_read_host ON engram.workspace FOR SELECT TO pgengram_exec
  USING (workspace_id = (engram._host_scope()).workspace_id);
CREATE POLICY exec_read_host ON engram.principal FOR SELECT TO pgengram_exec
  USING (workspace_id = (engram._host_scope()).workspace_id);
CREATE POLICY exec_read_host ON engram.device FOR SELECT TO pgengram_exec
  USING (workspace_id = (engram._host_scope()).workspace_id AND device_id = (engram._host_scope()).device_id);
CREATE POLICY exec_read_host ON engram.grant_entry FOR SELECT TO pgengram_exec
  USING (workspace_id = (engram._host_scope()).workspace_id AND project_id = (engram._host_scope()).project_id
         AND principal_id = (engram._host_scope()).principal_id);
CREATE POLICY exec_read_host ON engram.personal_share FOR SELECT TO pgengram_exec
  USING (workspace_id = (engram._host_scope()).workspace_id AND recipient_project_id = (engram._host_scope()).project_id);
CREATE POLICY exec_read_host ON engram.project FOR SELECT TO pgengram_exec
  USING (workspace_id = (engram._host_scope()).workspace_id AND project_id = (engram._host_scope()).project_id);

-- As in 010, with the branch for a host application added.
CREATE OR REPLACE FUNCTION engram._active_scope()
RETURNS TABLE (workspace_id uuid, project_id uuid, principal_id uuid, device_id uuid,
               capabilities text[], allows_borrowed_reads boolean, workspace_policy text)
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
#variable_conflict use_column
BEGIN
  -- PL/pgSQL keeps the plan of each query for the session. The SQL version
  -- was planned again on every call, and row policies call it many times.
  RETURN QUERY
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
     AND (SELECT d.deployment_mode FROM engram.deployment d) = 'standard';

  IF pg_catalog.current_setting('engram.cross_project_read', true) = 'on' THEN
    RETURN QUERY
    SELECT al.workspace_id, pr.project_id, al.principal_id, al.device_id,
           ARRAY['read'], dv.allows_borrowed_reads, ws.workspace_policy
      FROM engram.agent_login al
      JOIN engram.device dv ON dv.workspace_id = al.workspace_id AND dv.device_id = al.device_id
      JOIN engram.workspace ws ON ws.workspace_id = al.workspace_id
      JOIN engram.project pr ON pr.workspace_id = al.workspace_id AND pr.project_id = engram._pinned_project()
                            AND pr.enrolment_mode = 'automatic'
     WHERE ws.workspace_policy = 'personal' AND ws.cross_project_reads
       AND dv.allows_borrowed_reads
       AND al.login_name = session_user
       AND al.login_oid = (SELECT r.oid FROM pg_catalog.pg_roles r WHERE r.rolname = session_user)
       AND al.revoked_at IS NULL AND (al.expires_at IS NULL OR al.expires_at > pg_catalog.now())
       AND dv.revoked_at IS NULL
       AND NOT EXISTS (SELECT 1 FROM engram.grant_entry ge
                        WHERE ge.workspace_id = al.workspace_id AND ge.project_id = pr.project_id
                          AND ge.principal_id = al.principal_id)
       AND (SELECT d.deployment_mode FROM engram.deployment d) = 'standard';
  END IF;

  -- A call by a host application: the one row that engram_host.call wrote in
  -- this very transaction and removes before it returns. See host_scope. No
  -- setting takes part in this branch. Writing the row gave the transaction an
  -- id, so a transaction without one, such as a device's read, has no row.
  IF pg_catalog.pg_current_xact_id_if_assigned() IS NOT NULL THEN
    RETURN QUERY
    SELECT hs.workspace_id, hs.project_id, hs.principal_id, hs.device_id,
           ge.capabilities, dv.allows_borrowed_reads, ws.workspace_policy
      FROM engram.host_scope hs
      JOIN engram.device dv ON dv.workspace_id = hs.workspace_id AND dv.device_id = hs.device_id
      JOIN engram.grant_entry ge ON ge.workspace_id = hs.workspace_id AND ge.project_id = hs.project_id
                                AND ge.principal_id = hs.principal_id
      JOIN engram.workspace ws ON ws.workspace_id = hs.workspace_id
     WHERE hs.backend_pid       = pg_catalog.pg_backend_pid()
       AND hs.transaction_id    = pg_catalog.pg_current_xact_id_if_assigned()
       AND hs.server_started_at = pg_catalog.pg_postmaster_start_time()
       AND dv.revoked_at IS NULL
       AND ge.revoked_at IS NULL AND (ge.expires_at IS NULL OR ge.expires_at > pg_catalog.now());
  END IF;
END $$;
COMMENT ON FUNCTION engram._active_scope() IS 'The single active scope of the authenticated login, or no row. A per-project login has its one project. An agent login has the pinned project, when it is automatic, in its workspace and granted to its principal, in a standard deployment. During a cross-project call (engram.cross_project_read) an ungranted automatic project of a personal workspace that allows it is admitted for reading only. During engram_host.call, the workspace and person that call states.';

-- PostgreSQL 16 can grant a role without the right to SET ROLE to it, which
-- every device and agent login relies on. On 14 and 15 this schema serves a
-- host application only, so a login cannot be registered there. A database that
-- came from 14 or 15 keeps issuing functions without that option, so on 16 and
-- later the membership itself is checked; the functions grant it before they
-- register the login. The refusal undoes the login role as well, because it
-- ends the statement that issues it.
CREATE FUNCTION engram._login_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
BEGIN
  IF pg_catalog.current_setting('server_version_num')::integer < 160000 THEN
    RAISE EXCEPTION 'pgengram: a device or agent login needs PostgreSQL 16 or newer' USING ERRCODE = 'PE006';
  END IF;
  -- One role can hold a membership several times, from different grantors.
  IF (SELECT pg_catalog.bool_or(m.inherit_option) AND NOT pg_catalog.bool_or(m.set_option OR m.admin_option)
        FROM pg_catalog.pg_auth_members m
       WHERE m.member = NEW.login_oid AND m.roleid = 'pgengram_runtime'::pg_catalog.regrole) IS NOT TRUE THEN
    RAISE EXCEPTION 'pgengram: this login could use SET ROLE or would not inherit its rights; a database installed on PostgreSQL 14 or 15 is for a host application only' USING ERRCODE = 'PE006';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER login_guard BEFORE INSERT ON engram.device_login
  FOR EACH ROW EXECUTE FUNCTION engram._login_guard();
CREATE TRIGGER login_guard BEFORE INSERT ON engram.agent_login
  FOR EACH ROW EXECUTE FUNCTION engram._login_guard();

-- Erasing left the commit, branch and paths that a caller reported: on an
-- event that is blanked in place, and on the revision with which an erased case
-- ruled out a claim that stays. The two functions below clear them.
GRANT UPDATE (source_commit, source_branch) ON engram.case_event TO pgengram_admin;
GRANT UPDATE (source_commit, source_branch, source_paths) ON engram.claim_revision TO pgengram_admin;

-- _erase_claims and _erase are as in 006, except for four things.
--   Receipts and claim revisions are matched on the writer and the request id
--   together. A receipt is unique by both: two people in one project may use
--   the same request id, which is ordinary where a host application states the
--   person. Matching the request id alone removed the other person's receipt
--   and evidence and blanked the reason of their claim.
--   The commit, branch and paths above are cleared.
--   An erased claim's id is taken out of the events that flagged it.
--   A claim is locked before it is erased.
CREATE OR REPLACE FUNCTION engram_admin._erase_claims(p_workspace_id uuid, p_project_id uuid, p_claim_ids uuid[])
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  evidence_ids uuid[];
  writer_ids uuid[];
  request_ids uuid[];
  links_removed integer;
  support_removed integer;
  revisions_removed integer;
  claims_removed integer;
  evidence_removed integer;
  events_blanked integer;
  blanked_event_ids uuid[];
BEGIN
  IF p_claim_ids IS NULL OR pg_catalog.cardinality(p_claim_ids) = 0 THEN
    RETURN '{}'::jsonb;
  END IF;
  DELETE FROM engram.link l
   WHERE l.workspace_id = p_workspace_id AND l.project_id = p_project_id
     AND (l.from_claim = ANY (p_claim_ids) OR l.to_claim = ANY (p_claim_ids));
  GET DIAGNOSTICS links_removed = ROW_COUNT;

  SELECT pg_catalog.array_agg(DISTINCT sp.evidence_id) INTO evidence_ids
    FROM engram.support sp
   WHERE sp.workspace_id = p_workspace_id AND sp.project_id = p_project_id AND sp.claim_id = ANY (p_claim_ids);
  DELETE FROM engram.support sp
   WHERE sp.workspace_id = p_workspace_id AND sp.project_id = p_project_id AND sp.claim_id = ANY (p_claim_ids);
  GET DIAGNOSTICS support_removed = ROW_COUNT;

  SELECT pg_catalog.array_agg(cr.source_actor_principal_id), pg_catalog.array_agg(cr.request_id) INTO writer_ids, request_ids
    FROM engram.claim_revision cr
   WHERE cr.workspace_id = p_workspace_id AND cr.project_id = p_project_id AND cr.claim_id = ANY (p_claim_ids);
  DELETE FROM engram.claim_revision cr
   WHERE cr.workspace_id = p_workspace_id AND cr.project_id = p_project_id AND cr.claim_id = ANY (p_claim_ids);
  GET DIAGNOSTICS revisions_removed = ROW_COUNT;
  DELETE FROM engram.claim c
   WHERE c.workspace_id = p_workspace_id AND c.project_id = p_project_id AND c.claim_id = ANY (p_claim_ids);
  GET DIAGNOSTICS claims_removed = ROW_COUNT;

  DELETE FROM engram.receipt r
   WHERE r.workspace_id = p_workspace_id AND r.project_id = p_project_id
     AND (r.principal_id, r.request_id) IN
         (SELECT w.writer_id, w.request_id FROM ROWS FROM (pg_catalog.unnest(writer_ids), pg_catalog.unnest(request_ids)) AS w(writer_id, request_id));

  -- Events that quote an erased claim are blanked, with everything they
  -- wrote elsewhere: the review reasons of claims they flagged, the case's
  -- next step if they set it, and evidence only they name.
  SELECT coalesce(pg_catalog.array_agg(ce.event_id), '{}'::uuid[]) INTO blanked_event_ids
    FROM engram.case_event ce
   WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id
     AND ce.payload ->> 'claim_id' = ANY (SELECT claim_id::text FROM pg_catalog.unnest(p_claim_ids) AS claim_id);
  PERFORM engram_admin._scrub_review_reasons(p_workspace_id, p_project_id, blanked_event_ids);
  evidence_ids := coalesce(evidence_ids, '{}'::uuid[]) || engram_admin._event_evidence_ids(p_workspace_id, p_project_id, blanked_event_ids);
  UPDATE engram.work_case wc
     SET next_step = NULL, next_step_seq = NULL
   WHERE wc.workspace_id = p_workspace_id AND wc.project_id = p_project_id
     AND EXISTS (SELECT 1 FROM engram.case_event ce
                  WHERE ce.workspace_id = wc.workspace_id AND ce.project_id = wc.project_id AND ce.case_id = wc.case_id
                    AND ce.event_id = ANY (blanked_event_ids) AND ce.seq = wc.next_step_seq);
  UPDATE engram.case_event ce
     SET summary = '[erased]', payload = pg_catalog.jsonb_build_object('erased', true), session_label = NULL,
         source_commit = NULL, source_branch = NULL
   WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id AND ce.event_id = ANY (blanked_event_ids);
  GET DIAGNOSTICS events_blanked = ROW_COUNT;
  -- An event that only flagged an erased claim for review stays, without its id.
  UPDATE engram.case_event ce
     SET payload = (ce.payload - 'flagged_claims') || coalesce(
           (SELECT pg_catalog.jsonb_build_object('flagged_claims', pg_catalog.jsonb_agg(flagged.claim_id ORDER BY flagged.position))
              FROM pg_catalog.jsonb_array_elements_text(ce.payload -> 'flagged_claims') WITH ORDINALITY AS flagged(claim_id, position)
             WHERE flagged.claim_id <> ALL (p_claim_ids::text[])
            HAVING pg_catalog.count(*) > 0), '{}'::jsonb)
   WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id
     AND ce.payload -> 'flagged_claims' ?| p_claim_ids::text[];
  evidence_removed := engram_admin._remove_unused_evidence(p_workspace_id, p_project_id, evidence_ids);

  RETURN pg_catalog.jsonb_build_object('claim', claims_removed, 'claim_revision', revisions_removed, 'support', support_removed,
                                       'link', links_removed, 'evidence', evidence_removed, 'case_event_blanked', events_blanked);
END $$;

CREATE OR REPLACE FUNCTION engram_admin._erase(p_workspace_id uuid, p_project_id uuid, p_target_kind text, p_target_id uuid, p_strict boolean)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  removed jsonb := '{}'::jsonb;
  claim_ids uuid[];
  writer_ids uuid[];
  request_ids uuid[];
  event_ids uuid[];
  evidence_ids uuid[];
  more_evidence_ids uuid[];
  evidence_removed integer := 0;
  events_removed integer := 0;
  cases_removed integer := 0;
  target_exists boolean;
BEGIN
  IF p_target_kind = 'claim' THEN
    -- The lock makes a second erasure wait and then find nothing, so that it
    -- does not overwrite the ledger's row counts with zeros.
    PERFORM 1 FROM engram.claim c
      WHERE c.workspace_id = p_workspace_id AND c.project_id = p_project_id AND c.claim_id = p_target_id FOR UPDATE;
    target_exists := FOUND;
    IF target_exists THEN
      removed := engram_admin._erase_claims(p_workspace_id, p_project_id, ARRAY[p_target_id]);
    END IF;
  ELSIF p_target_kind = 'case' THEN
    PERFORM 1 FROM engram.work_case wc
      WHERE wc.workspace_id = p_workspace_id AND wc.project_id = p_project_id AND wc.case_id = p_target_id FOR UPDATE;
    target_exists := FOUND;
    IF target_exists THEN
      SELECT coalesce(pg_catalog.array_agg(ce.event_id), '{}'::uuid[]), coalesce(pg_catalog.array_agg(ce.actor_principal_id), '{}'::uuid[]),
             coalesce(pg_catalog.array_agg(ce.request_id), '{}'::uuid[])
        INTO event_ids, writer_ids, request_ids
        FROM engram.case_event ce WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id AND ce.case_id = p_target_id;
      -- A claim flagged because of an event in this case quotes that event.
      PERFORM engram_admin._scrub_review_reasons(p_workspace_id, p_project_id, event_ids);
      evidence_ids := engram_admin._event_evidence_ids(p_workspace_id, p_project_id, event_ids);
      SELECT pg_catalog.array_agg(c.claim_id) INTO claim_ids
        FROM engram.claim c WHERE c.workspace_id = p_workspace_id AND c.project_id = p_project_id AND c.case_id = p_target_id;
      removed := engram_admin._erase_claims(p_workspace_id, p_project_id, claim_ids);
      -- An event of this case may have ruled out a claim filed elsewhere. That
      -- claim stays, with its status; the reason and the evidence this case
      -- gave for it go.
      SELECT coalesce(pg_catalog.array_agg(DISTINCT sp.evidence_id), '{}'::uuid[]) INTO more_evidence_ids
        FROM engram.claim_revision cr
        JOIN engram.support sp ON sp.workspace_id = cr.workspace_id AND sp.project_id = cr.project_id
                              AND sp.claim_id = cr.claim_id AND sp.revision = cr.revision
       WHERE cr.workspace_id = p_workspace_id AND cr.project_id = p_project_id
         AND (cr.source_actor_principal_id, cr.request_id) IN
             (SELECT w.writer_id, w.request_id FROM ROWS FROM (pg_catalog.unnest(writer_ids), pg_catalog.unnest(request_ids)) AS w(writer_id, request_id));
      DELETE FROM engram.support sp
       WHERE sp.workspace_id = p_workspace_id AND sp.project_id = p_project_id
         AND EXISTS (SELECT 1 FROM engram.claim_revision cr
                      WHERE cr.workspace_id = sp.workspace_id AND cr.project_id = sp.project_id
                        AND cr.claim_id = sp.claim_id AND cr.revision = sp.revision
                        AND (cr.source_actor_principal_id, cr.request_id) IN
                            (SELECT w.writer_id, w.request_id FROM ROWS FROM (pg_catalog.unnest(writer_ids), pg_catalog.unnest(request_ids)) AS w(writer_id, request_id)));
      UPDATE engram.claim_revision cr
         SET reason = '[erased]', session_label = NULL, source_commit = NULL, source_branch = NULL, source_paths = '{}'::text[]
       WHERE cr.workspace_id = p_workspace_id AND cr.project_id = p_project_id
         AND (cr.source_actor_principal_id, cr.request_id) IN
             (SELECT w.writer_id, w.request_id FROM ROWS FROM (pg_catalog.unnest(writer_ids), pg_catalog.unnest(request_ids)) AS w(writer_id, request_id));
      DELETE FROM engram.case_event ce WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id AND ce.case_id = p_target_id;
      GET DIAGNOSTICS events_removed = ROW_COUNT;
      evidence_removed := engram_admin._remove_unused_evidence(p_workspace_id, p_project_id, evidence_ids || more_evidence_ids);
      removed := removed || pg_catalog.jsonb_build_object('evidence', coalesce((removed ->> 'evidence')::integer, 0) + evidence_removed);
      DELETE FROM engram.work_case wc WHERE wc.workspace_id = p_workspace_id AND wc.project_id = p_project_id AND wc.case_id = p_target_id;
      GET DIAGNOSTICS cases_removed = ROW_COUNT;
      DELETE FROM engram.receipt r
       WHERE r.workspace_id = p_workspace_id AND r.project_id = p_project_id
         AND (r.principal_id, r.request_id) IN
             (SELECT w.writer_id, w.request_id FROM ROWS FROM (pg_catalog.unnest(writer_ids), pg_catalog.unnest(request_ids)) AS w(writer_id, request_id));
    END IF;
  ELSIF p_target_kind = 'project' THEN
    IF p_target_id IS DISTINCT FROM p_project_id THEN
      RAISE EXCEPTION 'pgengram: to erase a whole project the target id must be the project id' USING ERRCODE = 'PE006';
    END IF;
    SELECT EXISTS (SELECT 1 FROM engram.project p WHERE p.workspace_id = p_workspace_id AND p.project_id = p_project_id) INTO target_exists;
    IF target_exists THEN
      -- Stop new writes to this project's cases while its content is removed.
      PERFORM 1 FROM engram.work_case wc WHERE wc.workspace_id = p_workspace_id AND wc.project_id = p_project_id FOR UPDATE;
      SELECT pg_catalog.array_agg(c.claim_id) INTO claim_ids
        FROM engram.claim c WHERE c.workspace_id = p_workspace_id AND c.project_id = p_project_id;
      removed := engram_admin._erase_claims(p_workspace_id, p_project_id, claim_ids);
      DELETE FROM engram.case_event ce WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id;
      GET DIAGNOSTICS events_removed = ROW_COUNT;
      DELETE FROM engram.work_case wc WHERE wc.workspace_id = p_workspace_id AND wc.project_id = p_project_id;
      GET DIAGNOSTICS cases_removed = ROW_COUNT;
      DELETE FROM engram.evidence ev WHERE ev.workspace_id = p_workspace_id AND ev.project_id = p_project_id;
      DELETE FROM engram.receipt r WHERE r.workspace_id = p_workspace_id AND r.project_id = p_project_id;
    END IF;
  ELSE
    RAISE EXCEPTION 'pgengram: target kind must be case, claim or project' USING ERRCODE = 'PE006';
  END IF;

  IF NOT target_exists THEN
    IF p_strict THEN
      RAISE EXCEPTION 'pgengram: nothing with that id in that project' USING ERRCODE = 'PE004';
    END IF;
    RETURN pg_catalog.jsonb_build_object('found', false);
  END IF;
  removed := removed || pg_catalog.jsonb_build_object('case_event', events_removed, 'work_case', cases_removed,
                          'subject', engram_admin._remove_unused_subjects(p_workspace_id, p_project_id));
  RETURN pg_catalog.jsonb_build_object('found', true, 'removed', removed);
END $$;

GRANT USAGE, CREATE ON SCHEMA engram_host TO pgengram_admin;
GRANT CREATE ON SCHEMA engram TO pgengram_admin;
RESET ROLE;

-- call runs as the administration role and passes these on. Without a scope
-- each of them still answers PE001.
SET LOCAL ROLE pgengram_exec;
GRANT EXECUTE ON FUNCTION engram.open_case(uuid, uuid, jsonb), engram.checkpoint(uuid, uuid, jsonb),
                          engram.record_claim(uuid, uuid, jsonb), engram.revise_claim(uuid, uuid, jsonb),
                          engram.get_case(uuid, uuid, jsonb), engram.get_timeline(uuid, uuid, jsonb)
  TO pgengram_admin;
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
  IF pg_catalog.length(p_workspace_title) NOT BETWEEN 1 AND 300 THEN
    RAISE EXCEPTION 'pgengram: workspace title must be 1 to 300 characters' USING ERRCODE = 'PE006';
  END IF;

  SELECT hw.workspace_id INTO found_workspace_id FROM engram.host_workspace hw WHERE hw.workspace_key = p_workspace_key;
  IF FOUND THEN
    RETURN found_workspace_id;
  END IF;
  IF p_workspace_title IS NULL THEN
    RAISE EXCEPTION 'pgengram: a new workspace needs a title' USING ERRCODE = 'PE006';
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
COMMENT ON FUNCTION engram_host.ensure_workspace(text, text) IS 'The workspace for a host application''s key, created on first use as a restricted workspace with one project and one device. Creates the deployment, in standard mode, when there is none. The title is used only on creation and may be null for a key that exists. PE006 for a key outside 1 to 400 characters or a title outside 1 to 300.';

-- Runs with the rights of its caller, so it is of use to pgengram_admin only.
CREATE FUNCTION engram._host_principal(p_workspace_id uuid, p_project_id uuid, p_principal_key text)
RETURNS uuid
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  found_principal_id uuid;
BEGIN
  SELECT hp.principal_id INTO found_principal_id
    FROM engram.host_principal hp WHERE hp.workspace_id = p_workspace_id AND hp.principal_key = p_principal_key;
  IF FOUND THEN
    RETURN found_principal_id;
  END IF;

  -- The key comes first: of two first calls, the later waits here and then
  -- creates nothing. The foreign keys are checked when the statement ends.
  WITH new_person AS (
    INSERT INTO engram.host_principal (workspace_id, principal_key, principal_id)
    VALUES (p_workspace_id, p_principal_key, pg_catalog.gen_random_uuid())
    ON CONFLICT (workspace_id, principal_key) DO NOTHING
    RETURNING principal_id
  ), new_principal AS (
    -- A name holds 200 characters and a key 400. A cut key gets the id, so
    -- that two people never share a name.
    INSERT INTO engram.principal (workspace_id, principal_id, principal_alias)
    SELECT p_workspace_id, np.principal_id,
           CASE WHEN pg_catalog.length(p_principal_key) <= 200 THEN p_principal_key
                ELSE pg_catalog.left(p_principal_key, 163) || ' ' || np.principal_id::text END
      FROM new_person np
  )
  INSERT INTO engram.grant_entry (workspace_id, project_id, principal_id, capabilities)
  SELECT p_workspace_id, p_project_id, np.principal_id, ARRAY['read', 'write'] FROM new_person np;

  SELECT hp.principal_id INTO found_principal_id
    FROM engram.host_principal hp WHERE hp.workspace_id = p_workspace_id AND hp.principal_key = p_principal_key;
  RETURN found_principal_id;
END $$;
COMMENT ON FUNCTION engram._host_principal(uuid, uuid, text) IS 'The principal for a host application''s person, created on first use with read and write capabilities on the workspace''s one project. Revoking that grant shuts the person out; it is not created again.';

CREATE FUNCTION engram_host.call(p_workspace_key text, p_principal_key text, p_operation text, p_input jsonb)
RETURNS jsonb
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp SET jit = off AS $$
DECLARE
  target engram.host_workspace;
  target_deployment_id uuid;
  stated_principal_id uuid;
  result jsonb;
BEGIN
  IF p_operation IS NULL OR p_operation NOT IN ('open_case', 'checkpoint', 'record_claim', 'revise_claim', 'get_case', 'get_timeline') THEN
    RAISE EXCEPTION 'pgengram: unknown operation' USING ERRCODE = 'PE006';
  END IF;
  IF p_principal_key IS NULL OR pg_catalog.length(p_principal_key) NOT BETWEEN 1 AND 400 THEN
    RAISE EXCEPTION 'pgengram: principal key must be 1 to 400 characters' USING ERRCODE = 'PE006';
  END IF;
  SELECT hw.* INTO target FROM engram.host_workspace hw WHERE hw.workspace_key = p_workspace_key;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'pgengram: not available' USING ERRCODE = 'PE004';
  END IF;
  SELECT d.deployment_id INTO target_deployment_id FROM engram.deployment d;
  stated_principal_id := engram._host_principal(target.workspace_id, target.project_id, p_principal_key);

  INSERT INTO engram.host_scope (backend_pid, transaction_id, server_started_at, workspace_id, project_id, principal_id, device_id)
  VALUES (pg_catalog.pg_backend_pid(), pg_catalog.pg_current_xact_id(), pg_catalog.pg_postmaster_start_time(),
          target.workspace_id, target.project_id, stated_principal_id, target.device_id);

  -- This function has administration rights, so each operation is written out:
  -- no name is ever built from what the caller sent. There is no exception
  -- handler: an error undoes the row above together with everything else.
  CASE p_operation
    WHEN 'open_case'    THEN result := engram.open_case(target_deployment_id, target.project_id, p_input);
    WHEN 'checkpoint'   THEN result := engram.checkpoint(target_deployment_id, target.project_id, p_input);
    WHEN 'record_claim' THEN result := engram.record_claim(target_deployment_id, target.project_id, p_input);
    WHEN 'revise_claim' THEN result := engram.revise_claim(target_deployment_id, target.project_id, p_input);
    WHEN 'get_case'     THEN result := engram.get_case(target_deployment_id, target.project_id, p_input);
    WHEN 'get_timeline' THEN result := engram.get_timeline(target_deployment_id, target.project_id, p_input);
  END CASE;

  DELETE FROM engram.host_scope hs
   WHERE hs.backend_pid = pg_catalog.pg_backend_pid()
     AND hs.transaction_id = pg_catalog.pg_current_xact_id()
     AND hs.server_started_at = pg_catalog.pg_postmaster_start_time();
  -- _resolve_scope left the project id where the caller could read it.
  PERFORM pg_catalog.set_config('engram.pinned_project', '', true);
  RETURN result;
END $$;
COMMENT ON FUNCTION engram_host.call(text, text, text, jsonb) IS 'Runs one operation (open_case, checkpoint, record_claim, revise_claim, get_case or get_timeline) in the workspace of a key, as the stated person, who is created on first use. Input, result and errors are those of the operation. Needs a read-write transaction, reads included. PE004 for an unknown workspace key, PE006 for an unknown operation or a person key outside 1 to 400 characters, PE001 for a revoked person, and for a device login with a project of its own that reaches this through a function of the host application, because it would have two scopes. An agent login has a scope only in the project its own call names, so here it has the stated one alone.';

-- The host application's own workspaces are the only ones it can erase from or
-- export. Both functions take the project from the key and pass it to the
-- owner's functions of 006 and 007, which stay inside the project they are given.
CREATE FUNCTION engram_host.erase(p_workspace_key text, p_target_kind text, p_target_id uuid)
RETURNS jsonb
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  target engram.host_workspace;
BEGIN
  IF p_target_kind IS NULL OR p_target_kind NOT IN ('case', 'claim') THEN
    RAISE EXCEPTION 'pgengram: target kind must be case or claim' USING ERRCODE = 'PE006';
  END IF;
  -- One refusal, so that an unknown key, an unknown id and an id of another
  -- workspace cannot be told apart. The row lock makes a second erasure of the
  -- same target wait, and then find nothing.
  SELECT hw.* INTO target FROM engram.host_workspace hw WHERE hw.workspace_key = p_workspace_key;
  IF p_target_kind = 'case' THEN
    PERFORM 1 FROM engram.work_case wc
      WHERE wc.workspace_id = target.workspace_id AND wc.project_id = target.project_id AND wc.case_id = p_target_id FOR UPDATE;
  ELSE
    PERFORM 1 FROM engram.claim c
      WHERE c.workspace_id = target.workspace_id AND c.project_id = target.project_id AND c.claim_id = p_target_id FOR UPDATE;
  END IF;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'pgengram: not available' USING ERRCODE = 'PE004';
  END IF;
  RETURN engram_admin.erase(target.workspace_id, target.project_id, p_target_kind, p_target_id);
END $$;
COMMENT ON FUNCTION engram_host.erase(text, text, uuid) IS 'Erases one case or claim of the workspace of a key, as engram_admin.erase does, and returns the ledger entry''s id with the row counts. Cannot be undone. The ledger keeps ids, the time and counts. People stay. PE006 for any other target kind, PE004 when the workspace key is unknown or the workspace has no such case or claim.';

CREATE FUNCTION engram_host.export(p_workspace_key text)
RETURNS SETOF jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  target engram.host_workspace;
BEGIN
  SELECT hw.* INTO target FROM engram.host_workspace hw WHERE hw.workspace_key = p_workspace_key;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'pgengram: not available' USING ERRCODE = 'PE004';
  END IF;
  RETURN QUERY SELECT exported.record FROM engram_admin.export_project(target.workspace_id, target.project_id) AS exported(record);
END $$;
COMMENT ON FUNCTION engram_host.export(text) IS 'Every stored record of the workspace of a key, one JSON object per row, as engram_admin.export_project returns them. Leaves out the workspace key and which key belongs to which person. People appear by id and name; the name is the key itself, or the start of it when the key is longer than 200 characters. PE004 for an unknown workspace key.';

GRANT EXECUTE ON FUNCTION engram_host.ensure_workspace(text, text), engram_host.call(text, text, text, jsonb),
                          engram_host.erase(text, text, uuid), engram_host.export(text) TO pgengram_host;

RESET ROLE;

SET LOCAL ROLE pgengram_owner;
REVOKE CREATE ON SCHEMA engram_host, engram FROM pgengram_admin;

RESET ROLE;
