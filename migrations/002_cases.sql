-- pgengram 002: subjects, work cases, the append-only case ledger, evidence
-- and idempotency receipts. Every row carries (workspace_id, project_id) and
-- every reference is a composite foreign key, so a link cannot cross a project.

SET LOCAL ROLE pgengram_owner;

CREATE TABLE engram.subject (
  workspace_id   uuid NOT NULL,
  project_id     uuid NOT NULL,
  subject_id     uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid(),
  subject_kind   text NOT NULL CHECK (pg_catalog.length(subject_kind) BETWEEN 1 AND 60),
  external_key   text NOT NULL CHECK (pg_catalog.length(external_key) BETWEEN 1 AND 400),
  metadata       jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (pg_catalog.octet_length(metadata::text) <= 4096),
  created_at     timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, project_id, subject_id),
  UNIQUE (workspace_id, project_id, subject_kind, external_key),
  FOREIGN KEY (workspace_id, project_id) REFERENCES engram.project (workspace_id, project_id)
);
CREATE INDEX subject_key_lower_idx ON engram.subject (workspace_id, pg_catalog.lower(external_key));
COMMENT ON TABLE engram.subject IS 'What a piece of work concerns: a repository path, test, symbol, query template or other stable external identifier.';

CREATE TABLE engram.work_case (
  workspace_id        uuid NOT NULL,
  project_id          uuid NOT NULL,
  case_id             uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid(),
  case_state          text NOT NULL DEFAULT 'open' CHECK (case_state IN ('open', 'monitoring', 'resolved', 'abandoned')),
  case_title          text NOT NULL CHECK (pg_catalog.length(case_title) BETWEEN 1 AND 300),
  subject_id          uuid,
  owner_principal_id  uuid NOT NULL,
  revision            integer NOT NULL DEFAULT 1 CHECK (revision >= 1),
  next_step           text CHECK (pg_catalog.length(next_step) <= 1000),
  next_step_seq       integer,
  next_review_at      timestamptz,
  search_tsv          tsvector GENERATED ALWAYS AS (
                        pg_catalog.to_tsvector('english'::regconfig, case_title || ' ' || coalesce(next_step, ''))) STORED,
  created_at          timestamptz NOT NULL DEFAULT pg_catalog.now(),
  updated_at          timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, project_id, case_id),
  FOREIGN KEY (workspace_id, project_id) REFERENCES engram.project (workspace_id, project_id),
  FOREIGN KEY (workspace_id, project_id, subject_id) REFERENCES engram.subject (workspace_id, project_id, subject_id),
  FOREIGN KEY (workspace_id, owner_principal_id) REFERENCES engram.principal (workspace_id, principal_id)
);
COMMENT ON TABLE engram.work_case IS 'Projection of one unit of unfinished work: current state, revision and the single next step. The authoritative history is case_event.';
COMMENT ON COLUMN engram.work_case.revision IS 'Optimistic concurrency token; equals the sequence number of the latest event.';
CREATE INDEX work_case_open_idx ON engram.work_case (workspace_id, project_id, case_state, next_review_at);
CREATE INDEX work_case_subject_idx ON engram.work_case (workspace_id, project_id, subject_id);
CREATE INDEX work_case_search_idx ON engram.work_case USING gin (search_tsv);

CREATE TABLE engram.case_event (
  workspace_id        uuid NOT NULL,
  project_id          uuid NOT NULL,
  case_id             uuid NOT NULL,
  seq                 integer NOT NULL CHECK (seq >= 1),
  event_id            uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid(),
  event_kind          text NOT NULL CHECK (event_kind IN (
                        'case_opened', 'observation', 'attempt', 'test_result', 'hypothesis_proposed',
                        'hypothesis_ruled_out', 'decision', 'correction', 'outcome', 'note',
                        'source_reverted', 'case_closed', 'case_reopened', 'state_changed')),
  summary             text NOT NULL CHECK (pg_catalog.length(summary) BETWEEN 1 AND 2000),
  actor_principal_id  uuid NOT NULL,
  device_id           uuid NOT NULL,
  recorded_at         timestamptz NOT NULL DEFAULT pg_catalog.now(),
  observed_at         timestamptz,
  payload             jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (pg_catalog.octet_length(payload::text) <= 16384),
  source_commit       text CHECK (source_commit ~ '^[0-9a-f]{7,64}$'),
  source_branch       text CHECK (pg_catalog.length(source_branch) <= 255),
  session_label       text CHECK (pg_catalog.length(session_label) <= 200),
  request_id          uuid NOT NULL,
  PRIMARY KEY (workspace_id, project_id, case_id, seq),
  UNIQUE (workspace_id, project_id, event_id),
  FOREIGN KEY (workspace_id, project_id, case_id) REFERENCES engram.work_case (workspace_id, project_id, case_id),
  FOREIGN KEY (workspace_id, actor_principal_id) REFERENCES engram.principal (workspace_id, principal_id),
  FOREIGN KEY (workspace_id, device_id) REFERENCES engram.device (workspace_id, device_id)
);
COMMENT ON TABLE engram.case_event IS 'Append-only ledger of dated observations, attempts, corrections and outcomes. Only actor_principal_id and device_id are authoritative; commit, branch and session are caller-reported provenance.';
COMMENT ON COLUMN engram.case_event.recorded_at IS 'When pgengram stored the event (transaction time).';
COMMENT ON COLUMN engram.case_event.observed_at IS 'When the reported thing happened, if the caller knows it.';
CREATE INDEX case_event_recorded_idx ON engram.case_event (workspace_id, project_id, recorded_at DESC);

CREATE TABLE engram.evidence (
  workspace_id            uuid NOT NULL,
  project_id              uuid NOT NULL,
  evidence_id             uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid(),
  source_type             text NOT NULL CHECK (source_type IN (
                            'test_run', 'ci_run', 'commit', 'file', 'url', 'report', 'human_review', 'observation', 'other')),
  external_ref            text NOT NULL CHECK (pg_catalog.length(external_ref) BETWEEN 1 AND 1000),
  digest                  text NOT NULL DEFAULT '' CHECK (pg_catalog.length(digest) <= 200),
  summary                 text CHECK (pg_catalog.length(summary) <= 1000),
  observed_range          tstzrange,
  coverage                text CHECK (pg_catalog.length(coverage) <= 500),
  source_commit           text CHECK (source_commit ~ '^[0-9a-f]{7,64}$'),
  source_paths            text[] NOT NULL DEFAULT '{}'::text[] CHECK (pg_catalog.cardinality(source_paths) <= 50),
  expires_at              timestamptz,
  recorded_by_principal_id uuid NOT NULL,
  recorded_at             timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, project_id, evidence_id),
  UNIQUE (workspace_id, project_id, source_type, external_ref, digest),
  FOREIGN KEY (workspace_id, project_id) REFERENCES engram.project (workspace_id, project_id),
  FOREIGN KEY (workspace_id, recorded_by_principal_id) REFERENCES engram.principal (workspace_id, principal_id)
);
COMMENT ON TABLE engram.evidence IS 'Pointer to a source. Unique per (type, reference, digest) so repeated copies of one report never count as independent confirmation.';

CREATE TABLE engram.receipt (
  workspace_id        uuid NOT NULL,
  project_id          uuid NOT NULL,
  principal_id        uuid NOT NULL,
  request_id          uuid NOT NULL,
  operation           text NOT NULL,
  payload_digest      text NOT NULL,
  result              jsonb CHECK (pg_catalog.octet_length(result::text) <= 1024),
  created_at          timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, project_id, principal_id, request_id),
  FOREIGN KEY (workspace_id, project_id) REFERENCES engram.project (workspace_id, project_id)
);
COMMENT ON TABLE engram.receipt IS 'Idempotency record per principal and request id. Holds a payload digest and result identifiers only, never content.';

ALTER TABLE engram.subject     ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.subject     FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.work_case   ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.work_case   FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.case_event  ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.case_event  FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.evidence    ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.evidence    FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.receipt     ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.receipt     FORCE ROW LEVEL SECURITY;

-- History is immutable for the runtime: no DELETE anywhere, UPDATE only on projections.
GRANT SELECT, INSERT ON engram.subject, engram.case_event, engram.evidence TO pgengram_exec;
GRANT SELECT, INSERT, UPDATE ON engram.work_case, engram.receipt TO pgengram_exec;

CREATE POLICY exec_read ON engram.subject FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc));
CREATE POLICY exec_insert ON engram.subject FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                              WHERE 'write' = ANY (sc.capabilities)));

CREATE POLICY exec_read ON engram.work_case FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc));
CREATE POLICY exec_insert ON engram.work_case FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                              WHERE 'write' = ANY (sc.capabilities)));
CREATE POLICY exec_update ON engram.work_case FOR UPDATE TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                         WHERE 'write' = ANY (sc.capabilities)))
  WITH CHECK ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                              WHERE 'write' = ANY (sc.capabilities)));

CREATE POLICY exec_read ON engram.case_event FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc));
CREATE POLICY exec_insert ON engram.case_event FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id, actor_principal_id, device_id) IN
              (SELECT sc.workspace_id, sc.project_id, sc.principal_id, sc.device_id FROM engram._active_scope() sc
                WHERE 'write' = ANY (sc.capabilities)));

CREATE POLICY exec_insert ON engram.evidence FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id, recorded_by_principal_id) IN
              (SELECT sc.workspace_id, sc.project_id, sc.principal_id FROM engram._active_scope() sc
                WHERE 'write' = ANY (sc.capabilities)));
-- The evidence read policy is completed in 003 once claims exist (borrowed
-- evidence is visible only through a shareable claim).
CREATE POLICY exec_read ON engram.evidence FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc));

CREATE POLICY exec_read ON engram.receipt FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id, principal_id) IN
         (SELECT sc.workspace_id, sc.project_id, sc.principal_id FROM engram._active_scope() sc));
CREATE POLICY exec_insert ON engram.receipt FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id, principal_id) IN
              (SELECT sc.workspace_id, sc.project_id, sc.principal_id FROM engram._active_scope() sc
                WHERE 'write' = ANY (sc.capabilities)));
CREATE POLICY exec_update ON engram.receipt FOR UPDATE TO pgengram_exec
  USING ((workspace_id, project_id, principal_id) IN
         (SELECT sc.workspace_id, sc.project_id, sc.principal_id FROM engram._active_scope() sc
           WHERE 'write' = ANY (sc.capabilities)))
  WITH CHECK ((workspace_id, project_id, principal_id) IN
              (SELECT sc.workspace_id, sc.project_id, sc.principal_id FROM engram._active_scope() sc
                WHERE 'write' = ANY (sc.capabilities)));

RESET ROLE;
