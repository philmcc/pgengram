-- pgengram 006: data lifecycle for the deployment owner.
--   export_project     every stored record of ONE project, as JSON lines
--   erase              remove a case, a claim or a whole project's content
--   erasure_ledger     the non-content record of what was erased
--   reapply_erasures   erase again after a restore from an older backup
--
-- None of this is reachable from a device login: the functions live in
-- engram_admin, are executable by pgengram_admin only, and run with the
-- administrator's own rights (never SECURITY DEFINER). The administrator
-- group is the only role given a policy to read and delete content rows.
--
-- Erasure is the one place history is removed. Normal corrections never
-- delete; they add a revision.

SET LOCAL ROLE pgengram_owner;

CREATE TABLE engram.erasure (
  erasure_id    uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid() PRIMARY KEY,
  workspace_id  uuid NOT NULL,
  project_id    uuid NOT NULL,
  target_kind   text NOT NULL CHECK (target_kind IN ('case', 'claim', 'project')),
  target_id     uuid NOT NULL,
  erased_at     timestamptz NOT NULL DEFAULT pg_catalog.now(),
  removed       jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (pg_catalog.octet_length(removed::text) <= 1024),
  UNIQUE (workspace_id, project_id, target_kind, target_id)
);
COMMENT ON TABLE engram.erasure IS 'Deletion ledger. Identifiers, time and row counts only: never titles, summaries or any other erased content. Exported and kept apart from backups so erasures can be applied again after a restore.';
COMMENT ON COLUMN engram.erasure.target_id IS 'The erased case or claim id; for a whole project, the project id.';
COMMENT ON COLUMN engram.erasure.removed IS 'Row counts per table removed by this erasure. No content.';

ALTER TABLE engram.erasure ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.erasure FORCE ROW LEVEL SECURITY;
CREATE POLICY admin_lifecycle ON engram.erasure TO pgengram_admin USING (true) WITH CHECK (true);
GRANT SELECT, INSERT, UPDATE ON engram.erasure TO pgengram_admin;

-- Until now no role but the runtime executor had a policy on content tables.
-- The lifecycle functions run as the administrator, so the administrator
-- group gets read and delete, plus the two updates erasure needs.
CREATE POLICY admin_lifecycle ON engram.subject        TO pgengram_admin USING (true) WITH CHECK (true);
CREATE POLICY admin_lifecycle ON engram.work_case      TO pgengram_admin USING (true) WITH CHECK (true);
CREATE POLICY admin_lifecycle ON engram.case_event     TO pgengram_admin USING (true) WITH CHECK (true);
CREATE POLICY admin_lifecycle ON engram.evidence       TO pgengram_admin USING (true) WITH CHECK (true);
CREATE POLICY admin_lifecycle ON engram.receipt        TO pgengram_admin USING (true) WITH CHECK (true);
CREATE POLICY admin_lifecycle ON engram.claim          TO pgengram_admin USING (true) WITH CHECK (true);
CREATE POLICY admin_lifecycle ON engram.claim_revision TO pgengram_admin USING (true) WITH CHECK (true);
CREATE POLICY admin_lifecycle ON engram.support        TO pgengram_admin USING (true) WITH CHECK (true);
CREATE POLICY admin_lifecycle ON engram.link           TO pgengram_admin USING (true) WITH CHECK (true);
GRANT SELECT, DELETE ON engram.subject, engram.work_case, engram.case_event, engram.evidence, engram.receipt,
                        engram.claim, engram.claim_revision, engram.support, engram.link TO pgengram_admin;
GRANT UPDATE (summary, payload, session_label) ON engram.case_event TO pgengram_admin;
GRANT UPDATE (review_reason) ON engram.claim TO pgengram_admin;
GRANT UPDATE (reason, session_label) ON engram.claim_revision TO pgengram_admin;
-- Row locks (SELECT ... FOR UPDATE) on a case while it is erased need an update
-- right; the next step is cleared when the event that set it is blanked.
GRANT UPDATE (updated_at, next_step, next_step_seq) ON engram.work_case TO pgengram_admin;

CREATE FUNCTION engram_admin._assert_project(p_workspace_id uuid, p_project_id uuid)
RETURNS void
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM engram.project p WHERE p.workspace_id = p_workspace_id AND p.project_id = p_project_id) THEN
    RAISE EXCEPTION 'pgengram: no such project in that workspace' USING ERRCODE = 'PE004';
  END IF;
END $$;

-- ---------------------------------------------------------------------------
-- Export
-- ---------------------------------------------------------------------------
-- One JSON object per stored row of one project. Derived search columns and
-- idempotency receipts are left out: they hold nothing the rows do not.
CREATE FUNCTION engram_admin.export_project(p_workspace_id uuid, p_project_id uuid)
RETURNS SETOF jsonb
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
BEGIN
  PERFORM engram_admin._assert_project(p_workspace_id, p_project_id);
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'project', 'row', pg_catalog.to_jsonb(p))
    FROM engram.project p WHERE p.workspace_id = p_workspace_id AND p.project_id = p_project_id;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'principal', 'row',
                        pg_catalog.jsonb_build_object('principal_id', pr.principal_id, 'principal_alias', pr.principal_alias))
    FROM engram.principal pr
   WHERE pr.workspace_id = p_workspace_id
     AND (EXISTS (SELECT 1 FROM engram.case_event ce WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id
                     AND ce.actor_principal_id = pr.principal_id)
       OR EXISTS (SELECT 1 FROM engram.claim_revision cr WHERE cr.workspace_id = p_workspace_id AND cr.project_id = p_project_id
                     AND pr.principal_id IN (cr.source_actor_principal_id, cr.verified_by_principal_id)))
   ORDER BY pr.principal_id;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'subject', 'row', pg_catalog.to_jsonb(s))
    FROM engram.subject s WHERE s.workspace_id = p_workspace_id AND s.project_id = p_project_id ORDER BY s.created_at, s.subject_id;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'work_case', 'row', pg_catalog.to_jsonb(wc) - 'search_tsv')
    FROM engram.work_case wc WHERE wc.workspace_id = p_workspace_id AND wc.project_id = p_project_id ORDER BY wc.created_at, wc.case_id;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'case_event', 'row', pg_catalog.to_jsonb(ce))
    FROM engram.case_event ce WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id ORDER BY ce.case_id, ce.seq;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'evidence', 'row', pg_catalog.to_jsonb(ev))
    FROM engram.evidence ev WHERE ev.workspace_id = p_workspace_id AND ev.project_id = p_project_id ORDER BY ev.recorded_at, ev.evidence_id;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'claim', 'row', pg_catalog.to_jsonb(c))
    FROM engram.claim c WHERE c.workspace_id = p_workspace_id AND c.project_id = p_project_id ORDER BY c.created_at, c.claim_id;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'claim_revision', 'row', pg_catalog.to_jsonb(cr) - 'search_tsv')
    FROM engram.claim_revision cr WHERE cr.workspace_id = p_workspace_id AND cr.project_id = p_project_id ORDER BY cr.claim_id, cr.revision;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'support', 'row', pg_catalog.to_jsonb(sp))
    FROM engram.support sp WHERE sp.workspace_id = p_workspace_id AND sp.project_id = p_project_id ORDER BY sp.claim_id, sp.revision, sp.evidence_id;
  RETURN QUERY SELECT pg_catalog.jsonb_build_object('table', 'link', 'row', pg_catalog.to_jsonb(l))
    FROM engram.link l WHERE l.workspace_id = p_workspace_id AND l.project_id = p_project_id ORDER BY l.created_at, l.from_claim, l.to_claim;
END $$;

-- ---------------------------------------------------------------------------
-- Erasure
-- A claim flagged by a source_reverted event quotes that event's summary in
-- its review reason. The flagged claims are named in the event, so they are
-- found by id; matching on the quoted text would miss a truncated quote.
CREATE FUNCTION engram_admin._scrub_review_reasons(p_workspace_id uuid, p_project_id uuid, p_event_ids uuid[])
RETURNS void
LANGUAGE sql SET search_path = pg_catalog, engram, pg_temp AS $$
  UPDATE engram.claim c
     SET review_reason = 'Flagged for review; the record that caused the flag was erased.'
   WHERE c.workspace_id = p_workspace_id AND c.project_id = p_project_id AND c.review_reason IS NOT NULL
     AND c.claim_id::text IN (SELECT pg_catalog.jsonb_array_elements_text(ce.payload -> 'flagged_claims')
                                FROM engram.case_event ce
                               WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id
                                 AND ce.event_id = ANY (p_event_ids)
                                 AND pg_catalog.jsonb_typeof(ce.payload -> 'flagged_claims') = 'array')
$$;

-- Evidence recorded through an event is named only in that event's payload
-- unless it also supports a claim.
CREATE FUNCTION engram_admin._event_evidence_ids(p_workspace_id uuid, p_project_id uuid, p_event_ids uuid[])
RETURNS uuid[]
LANGUAGE sql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
  SELECT coalesce(pg_catalog.array_agg(DISTINCT named.evidence_id::uuid), '{}'::uuid[])
    FROM engram.case_event ce
   CROSS JOIN LATERAL pg_catalog.jsonb_array_elements_text(ce.payload -> 'evidence') AS named(evidence_id)
   WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id AND ce.event_id = ANY (p_event_ids)
     AND pg_catalog.jsonb_typeof(ce.payload -> 'evidence') = 'array'
$$;

-- Deletes the given evidence unless a claim still rests on it or a remaining
-- event still names it.
CREATE FUNCTION engram_admin._remove_unused_evidence(p_workspace_id uuid, p_project_id uuid, p_evidence_ids uuid[])
RETURNS integer
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  evidence_removed integer;
BEGIN
  DELETE FROM engram.evidence ev
   WHERE ev.workspace_id = p_workspace_id AND ev.project_id = p_project_id AND ev.evidence_id = ANY (p_evidence_ids)
     AND NOT EXISTS (SELECT 1 FROM engram.support sp
                      WHERE sp.workspace_id = ev.workspace_id AND sp.project_id = ev.project_id AND sp.evidence_id = ev.evidence_id)
     AND NOT EXISTS (SELECT 1 FROM engram.case_event ce
                      WHERE ce.workspace_id = ev.workspace_id AND ce.project_id = ev.project_id
                        AND pg_catalog.jsonb_typeof(ce.payload -> 'evidence') = 'array'
                        AND ce.payload -> 'evidence' @> pg_catalog.to_jsonb(ev.evidence_id::text));
  GET DIAGNOSTICS evidence_removed = ROW_COUNT;
  RETURN evidence_removed;
END $$;

-- ---------------------------------------------------------------------------
-- Removes the given claims with everything derived from them: revisions (and
-- so their search vectors), links in both directions, attached evidence that
-- nothing else uses, and the idempotency receipts of the writes. Case events
-- that quote a claim are blanked in place: deleting them would break the
-- case's revision sequence.
CREATE FUNCTION engram_admin._erase_claims(p_workspace_id uuid, p_project_id uuid, p_claim_ids uuid[])
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  evidence_ids uuid[];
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

  SELECT pg_catalog.array_agg(cr.request_id) INTO request_ids
    FROM engram.claim_revision cr
   WHERE cr.workspace_id = p_workspace_id AND cr.project_id = p_project_id AND cr.claim_id = ANY (p_claim_ids);
  DELETE FROM engram.claim_revision cr
   WHERE cr.workspace_id = p_workspace_id AND cr.project_id = p_project_id AND cr.claim_id = ANY (p_claim_ids);
  GET DIAGNOSTICS revisions_removed = ROW_COUNT;
  DELETE FROM engram.claim c
   WHERE c.workspace_id = p_workspace_id AND c.project_id = p_project_id AND c.claim_id = ANY (p_claim_ids);
  GET DIAGNOSTICS claims_removed = ROW_COUNT;

  DELETE FROM engram.receipt r
   WHERE r.workspace_id = p_workspace_id AND r.project_id = p_project_id AND r.request_id = ANY (request_ids);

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
     SET summary = '[erased]', payload = pg_catalog.jsonb_build_object('erased', true), session_label = NULL
   WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id AND ce.event_id = ANY (blanked_event_ids);
  GET DIAGNOSTICS events_blanked = ROW_COUNT;
  evidence_removed := engram_admin._remove_unused_evidence(p_workspace_id, p_project_id, evidence_ids);

  RETURN pg_catalog.jsonb_build_object('claim', claims_removed, 'claim_revision', revisions_removed, 'support', support_removed,
                                       'link', links_removed, 'evidence', evidence_removed, 'case_event_blanked', events_blanked);
END $$;

-- Subjects name files, tests and symbols, so one that nothing refers to any
-- more is removed with the content that used it.
CREATE FUNCTION engram_admin._remove_unused_subjects(p_workspace_id uuid, p_project_id uuid)
RETURNS integer
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  subjects_removed integer;
BEGIN
  DELETE FROM engram.subject s
   WHERE s.workspace_id = p_workspace_id AND s.project_id = p_project_id
     AND NOT EXISTS (SELECT 1 FROM engram.work_case wc
                      WHERE wc.workspace_id = s.workspace_id AND wc.project_id = s.project_id AND wc.subject_id = s.subject_id)
     AND NOT EXISTS (SELECT 1 FROM engram.claim c
                      WHERE c.workspace_id = s.workspace_id AND c.project_id = s.project_id AND c.subject_id = s.subject_id);
  GET DIAGNOSTICS subjects_removed = ROW_COUNT;
  RETURN subjects_removed;
END $$;

-- p_strict: fail when the target does not exist. Reapplying a ledger after a
-- restore passes false, because the restored backup may predate the target.
CREATE FUNCTION engram_admin._erase(p_workspace_id uuid, p_project_id uuid, p_target_kind text, p_target_id uuid, p_strict boolean)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  removed jsonb := '{}'::jsonb;
  claim_ids uuid[];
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
    SELECT EXISTS (SELECT 1 FROM engram.claim c WHERE c.workspace_id = p_workspace_id AND c.project_id = p_project_id AND c.claim_id = p_target_id)
      INTO target_exists;
    IF target_exists THEN
      removed := engram_admin._erase_claims(p_workspace_id, p_project_id, ARRAY[p_target_id]);
    END IF;
  ELSIF p_target_kind = 'case' THEN
    PERFORM 1 FROM engram.work_case wc
      WHERE wc.workspace_id = p_workspace_id AND wc.project_id = p_project_id AND wc.case_id = p_target_id FOR UPDATE;
    target_exists := FOUND;
    IF target_exists THEN
      SELECT coalesce(pg_catalog.array_agg(ce.event_id), '{}'::uuid[]), coalesce(pg_catalog.array_agg(ce.request_id), '{}'::uuid[])
        INTO event_ids, request_ids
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
       WHERE cr.workspace_id = p_workspace_id AND cr.project_id = p_project_id AND cr.request_id = ANY (request_ids);
      DELETE FROM engram.support sp
       WHERE sp.workspace_id = p_workspace_id AND sp.project_id = p_project_id
         AND EXISTS (SELECT 1 FROM engram.claim_revision cr
                      WHERE cr.workspace_id = sp.workspace_id AND cr.project_id = sp.project_id
                        AND cr.claim_id = sp.claim_id AND cr.revision = sp.revision AND cr.request_id = ANY (request_ids));
      UPDATE engram.claim_revision cr
         SET reason = '[erased]', session_label = NULL
       WHERE cr.workspace_id = p_workspace_id AND cr.project_id = p_project_id AND cr.request_id = ANY (request_ids);
      DELETE FROM engram.case_event ce WHERE ce.workspace_id = p_workspace_id AND ce.project_id = p_project_id AND ce.case_id = p_target_id;
      GET DIAGNOSTICS events_removed = ROW_COUNT;
      evidence_removed := engram_admin._remove_unused_evidence(p_workspace_id, p_project_id, evidence_ids || more_evidence_ids);
      removed := removed || pg_catalog.jsonb_build_object('evidence', coalesce((removed ->> 'evidence')::integer, 0) + evidence_removed);
      DELETE FROM engram.work_case wc WHERE wc.workspace_id = p_workspace_id AND wc.project_id = p_project_id AND wc.case_id = p_target_id;
      GET DIAGNOSTICS cases_removed = ROW_COUNT;
      DELETE FROM engram.receipt r
       WHERE r.workspace_id = p_workspace_id AND r.project_id = p_project_id AND r.request_id = ANY (request_ids);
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

CREATE FUNCTION engram_admin.erase(p_workspace_id uuid, p_project_id uuid, p_target_kind text, p_target_id uuid)
RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog, engram, pg_temp AS $$
DECLARE
  outcome jsonb;
  ledger_id uuid;
BEGIN
  PERFORM engram_admin._assert_project(p_workspace_id, p_project_id);
  outcome := engram_admin._erase(p_workspace_id, p_project_id, p_target_kind, p_target_id, true);
  INSERT INTO engram.erasure (workspace_id, project_id, target_kind, target_id, removed)
  VALUES (p_workspace_id, p_project_id, p_target_kind, p_target_id, outcome -> 'removed')
  ON CONFLICT (workspace_id, project_id, target_kind, target_id)
    DO UPDATE SET removed = EXCLUDED.removed
  RETURNING erasure_id INTO ledger_id;
  RETURN pg_catalog.jsonb_build_object('erasure_id', ledger_id, 'removed', outcome -> 'removed');
END $$;

CREATE FUNCTION engram_admin.erasure_ledger()
RETURNS jsonb
LANGUAGE sql STABLE SET search_path = pg_catalog, engram, pg_temp AS $$
  SELECT coalesce(pg_catalog.jsonb_agg(pg_catalog.jsonb_build_object(
           'erasure_id', e.erasure_id, 'workspace_id', e.workspace_id, 'project_id', e.project_id,
           'target_kind', e.target_kind, 'target_id', e.target_id, 'erased_at', e.erased_at) ORDER BY e.erased_at, e.erasure_id), '[]'::jsonb)
    FROM engram.erasure e
$$;

-- Applies every entry of an exported ledger to this database: erases any
-- target that is present again (a restore from an older backup) and records
-- the entry if this database's own ledger lacks it.
CREATE FUNCTION engram_admin.reapply_erasures(p_ledger jsonb)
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
    outcome := engram_admin._erase((entry ->> 'workspace_id')::uuid, (entry ->> 'project_id')::uuid, entry ->> 'target_kind',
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

GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA engram_admin TO pgengram_admin;

RESET ROLE;
