-- pgengram 003: claims, immutable claim revisions, evidence support and
-- versioned typed links between exact claim revisions.

SET LOCAL ROLE pgengram_owner;

CREATE TABLE engram.claim (
  workspace_id        uuid NOT NULL,
  project_id          uuid NOT NULL,
  claim_id            uuid NOT NULL DEFAULT pg_catalog.gen_random_uuid(),
  subject_id          uuid NOT NULL,
  predicate           text NOT NULL CHECK (pg_catalog.length(predicate) BETWEEN 1 AND 300),
  claim_kind          text NOT NULL CHECK (claim_kind IN ('fact', 'preference', 'decision', 'hypothesis', 'procedure')),
  current_revision    integer NOT NULL DEFAULT 1 CHECK (current_revision >= 1),
  case_id             uuid,
  is_shareable        boolean NOT NULL DEFAULT false,
  review_flagged_at   timestamptz,
  review_reason       text CHECK (pg_catalog.length(review_reason) <= 1000),
  created_at          timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, project_id, claim_id),
  FOREIGN KEY (workspace_id, project_id, subject_id) REFERENCES engram.subject (workspace_id, project_id, subject_id),
  FOREIGN KEY (workspace_id, project_id, case_id) REFERENCES engram.work_case (workspace_id, project_id, case_id),
  CHECK (NOT is_shareable OR claim_kind <> 'hypothesis')
);
COMMENT ON TABLE engram.claim IS 'A fact, preference, decision, hypothesis or procedure about a subject. Content lives in claim_revision.';
COMMENT ON COLUMN engram.claim.is_shareable IS 'Explicit opt-in: only shareable claims can surface in another project through an active personal_share.';
COMMENT ON COLUMN engram.claim.review_flagged_at IS 'Set when an upstream source changed (for example a revert). Flags for revalidation without overturning the recorded status; cleared by the next revision.';
CREATE INDEX claim_subject_idx ON engram.claim (workspace_id, project_id, subject_id);
CREATE INDEX claim_case_idx ON engram.claim (workspace_id, project_id, case_id);

CREATE TABLE engram.claim_revision (
  workspace_id             uuid NOT NULL,
  project_id               uuid NOT NULL,
  claim_id                 uuid NOT NULL,
  revision                 integer NOT NULL CHECK (revision >= 1),
  value                    jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (pg_catalog.octet_length(value::text) <= 8192),
  claim_status             text NOT NULL CHECK (claim_status IN (
                             'proposed', 'supported', 'verified', 'disputed', 'ruled_out', 'superseded', 'withdrawn')),
  valid_during             tstzrange NOT NULL DEFAULT '(,)'::tstzrange,
  recorded_at              timestamptz NOT NULL DEFAULT pg_catalog.now(),
  source_actor_principal_id uuid NOT NULL,
  device_id                uuid NOT NULL,
  summary                  text NOT NULL CHECK (pg_catalog.length(summary) BETWEEN 1 AND 2000),
  reason                   text CHECK (pg_catalog.length(reason) <= 2000),
  identifiers              text[] NOT NULL DEFAULT '{}'::text[] CHECK (pg_catalog.cardinality(identifiers) <= 30),
  search_tsv               tsvector NOT NULL,
  verified_by_principal_id uuid,
  verification_method      text CHECK (pg_catalog.length(verification_method) <= 200),
  verified_source_revision text CHECK (pg_catalog.length(verified_source_revision) <= 200),
  source_commit            text CHECK (source_commit ~ '^[0-9a-f]{7,64}$'),
  source_branch            text CHECK (pg_catalog.length(source_branch) <= 255),
  source_paths             text[] NOT NULL DEFAULT '{}'::text[] CHECK (pg_catalog.cardinality(source_paths) <= 50),
  session_label            text CHECK (pg_catalog.length(session_label) <= 200),
  request_id               uuid NOT NULL,
  PRIMARY KEY (workspace_id, project_id, claim_id, revision),
  FOREIGN KEY (workspace_id, project_id, claim_id) REFERENCES engram.claim (workspace_id, project_id, claim_id),
  FOREIGN KEY (workspace_id, source_actor_principal_id) REFERENCES engram.principal (workspace_id, principal_id),
  FOREIGN KEY (workspace_id, device_id) REFERENCES engram.device (workspace_id, device_id),
  CHECK ((claim_status = 'verified') = (verified_by_principal_id IS NOT NULL)),
  CHECK (claim_status <> 'verified' OR (verification_method IS NOT NULL AND verified_source_revision IS NOT NULL))
);
COMMENT ON TABLE engram.claim_revision IS 'Immutable revision of a claim. recorded_at is knowledge time; valid_during is the period the statement is about. To answer "what did we believe at K about T" pick the latest revision recorded by K first, then test validity at T.';
COMMENT ON COLUMN engram.claim_revision.identifiers IS 'Exact, lower-cased code symbols, paths and external ids that must match without tokenisation.';
CREATE INDEX claim_revision_recorded_idx ON engram.claim_revision (workspace_id, project_id, claim_id, recorded_at DESC);
CREATE INDEX claim_revision_search_idx ON engram.claim_revision USING gin (search_tsv);
CREATE INDEX claim_revision_identifiers_idx ON engram.claim_revision USING gin (identifiers);

CREATE TABLE engram.support (
  workspace_id   uuid NOT NULL,
  project_id     uuid NOT NULL,
  claim_id       uuid NOT NULL,
  revision       integer NOT NULL,
  evidence_id    uuid NOT NULL,
  relation       text NOT NULL CHECK (relation IN ('supports', 'contradicts')),
  PRIMARY KEY (workspace_id, project_id, claim_id, revision, evidence_id),
  FOREIGN KEY (workspace_id, project_id, claim_id, revision)
    REFERENCES engram.claim_revision (workspace_id, project_id, claim_id, revision),
  FOREIGN KEY (workspace_id, project_id, evidence_id) REFERENCES engram.evidence (workspace_id, project_id, evidence_id)
);
COMMENT ON TABLE engram.support IS 'Evidence attached to an exact claim revision as supporting or contradicting it.';
CREATE INDEX support_evidence_idx ON engram.support (workspace_id, project_id, evidence_id);

CREATE TABLE engram.link (
  workspace_id    uuid NOT NULL,
  project_id      uuid NOT NULL,
  from_claim      uuid NOT NULL,
  from_revision   integer NOT NULL,
  to_claim        uuid NOT NULL,
  to_revision     integer NOT NULL,
  relation        text NOT NULL CHECK (relation IN ('supports', 'contradicts', 'motivated_by', 'supersedes', 'depends_on', 'verified_by')),
  created_at      timestamptz NOT NULL DEFAULT pg_catalog.now(),
  PRIMARY KEY (workspace_id, project_id, from_claim, from_revision, to_claim, to_revision, relation),
  FOREIGN KEY (workspace_id, project_id, from_claim, from_revision)
    REFERENCES engram.claim_revision (workspace_id, project_id, claim_id, revision),
  FOREIGN KEY (workspace_id, project_id, to_claim, to_revision)
    REFERENCES engram.claim_revision (workspace_id, project_id, claim_id, revision),
  CHECK (from_claim <> to_claim)
);
COMMENT ON TABLE engram.link IS 'Typed edge between exact claim revisions inside one project. Chronology never implies causation; a link grants no access.';
CREATE INDEX link_to_idx ON engram.link (workspace_id, project_id, to_claim, to_revision);

ALTER TABLE engram.claim           ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.claim           FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.claim_revision  ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.claim_revision  FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.support         ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.support         FORCE ROW LEVEL SECURITY;
ALTER TABLE engram.link            ENABLE ROW LEVEL SECURITY;
ALTER TABLE engram.link            FORCE ROW LEVEL SECURITY;

GRANT SELECT, INSERT, UPDATE ON engram.claim TO pgengram_exec;
GRANT SELECT, INSERT ON engram.claim_revision, engram.support, engram.link TO pgengram_exec;

-- A claim is readable in its own project, or when explicitly shareable and
-- its project is an active share source for this content class.
CREATE POLICY exec_read ON engram.claim FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc)
      OR (is_shareable AND (workspace_id, project_id, claim_kind) IN
            (SELECT bs.workspace_id, bs.source_project_id, bs.content_class FROM engram._borrowable_sources() bs)));
CREATE POLICY exec_insert ON engram.claim FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                              WHERE 'write' = ANY (sc.capabilities)));
CREATE POLICY exec_update ON engram.claim FOR UPDATE TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                         WHERE 'write' = ANY (sc.capabilities)))
  WITH CHECK ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                              WHERE 'write' = ANY (sc.capabilities)));

-- Child rows repeat the visibility check through their parent claim; a row is
-- never visible merely because something links to it.
CREATE POLICY exec_read ON engram.claim_revision FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc)
      OR EXISTS (SELECT 1 FROM engram.claim c
                  WHERE c.workspace_id = claim_revision.workspace_id AND c.project_id = claim_revision.project_id
                    AND c.claim_id = claim_revision.claim_id));
CREATE POLICY exec_insert ON engram.claim_revision FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id, source_actor_principal_id, device_id) IN
              (SELECT sc.workspace_id, sc.project_id, sc.principal_id, sc.device_id FROM engram._active_scope() sc
                WHERE 'write' = ANY (sc.capabilities)));

CREATE POLICY exec_read ON engram.support FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc)
      OR EXISTS (SELECT 1 FROM engram.claim c
                  WHERE c.workspace_id = support.workspace_id AND c.project_id = support.project_id
                    AND c.claim_id = support.claim_id));
CREATE POLICY exec_insert ON engram.support FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                              WHERE 'write' = ANY (sc.capabilities)));

CREATE POLICY exec_read ON engram.link FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc));
CREATE POLICY exec_insert ON engram.link FOR INSERT TO pgengram_exec
  WITH CHECK ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc
                                              WHERE 'write' = ANY (sc.capabilities)));

-- Borrowed evidence is visible only while it supports a claim that is itself
-- visible to the reader (the claim policy above applies inside the subquery).
DROP POLICY exec_read ON engram.evidence;
CREATE POLICY exec_read ON engram.evidence FOR SELECT TO pgengram_exec
  USING ((workspace_id, project_id) IN (SELECT sc.workspace_id, sc.project_id FROM engram._active_scope() sc)
      OR EXISTS (SELECT 1 FROM engram.support s
                  WHERE s.workspace_id = evidence.workspace_id AND s.project_id = evidence.project_id
                    AND s.evidence_id = evidence.evidence_id));

RESET ROLE;
