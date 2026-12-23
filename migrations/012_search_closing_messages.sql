-- pgengram 012: search_projects also finds what recent sessions last said.
-- Who may call it is unchanged. See docs/adr/003-several-agents.md.

SET LOCAL ROLE pgengram_owner;
GRANT CREATE ON SCHEMA engram TO pgengram_exec;
RESET ROLE;

SET LOCAL ROLE pgengram_exec;

CREATE OR REPLACE FUNCTION engram.search_projects(p_expected_deployment_id uuid, p_expected_project_id uuid, p_input jsonb)
RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog, engram, pg_temp SET jit = off AS $$
DECLARE
  scope engram.request_scope;
  readable uuid[];
  cutoff timestamptz;
  this_project uuid;
  title text;
  query_text text;
  query_lexemes text[];
  query_tokens text[];
  prefilter tsquery;
  result_limit integer;
  hits jsonb := '[]'::jsonb;
BEGIN
  scope := engram._resolve_scope(p_expected_deployment_id, p_expected_project_id, 'read');
  PERFORM engram._assert_input(p_input, ARRAY['query', 'limit'], ARRAY['query']);
  query_text := pg_catalog.btrim(p_input ->> 'query');
  IF query_text = '' OR pg_catalog.length(query_text) > 500 THEN
    RAISE EXCEPTION 'pgengram: query must be 1 to 500 characters' USING ERRCODE = 'PE006';
  END IF;
  result_limit := least(greatest(coalesce((p_input ->> 'limit')::integer, 10), 1), 30);
  query_lexemes := engram._query_lexemes(query_text);
  query_tokens := engram._query_tokens(query_text);
  prefilter := engram._or_query(query_lexemes);
  cutoff := engram._retention_cutoff(scope.workspace_id);
  readable := engram._begin_cross_project_read(scope);
  FOREACH this_project IN ARRAY readable LOOP
    PERFORM pg_catalog.set_config('engram.pinned_project', this_project::text, true);
    SELECT pr.project_title INTO title FROM engram.project pr
     WHERE pr.workspace_id = scope.workspace_id AND pr.project_id = this_project;
    -- Only what is in force: the current revision, in a live status, valid now.
    hits := hits || coalesce((
      SELECT pg_catalog.jsonb_agg(best.item) FROM (
        SELECT pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object(
                 'record', 'claim', 'project_title', title, 'is_current_project', this_project = scope.project_id,
                 'claim_kind', c.claim_kind, 'status', cr.claim_status, 'summary', pg_catalog.left(cr.summary, 500),
                 'reason', pg_catalog.left(cr.reason, 300), 'recorded_at', cr.recorded_at,
                 'label', CASE WHEN c.origin = 'extracted' AND c.current_revision = 1
                               THEN 'extracted by a model from a recorded session, not reviewed' END,
                 'score', measured.score)) AS item
          FROM engram.claim c
          JOIN engram.claim_revision cr ON cr.workspace_id = c.workspace_id AND cr.project_id = c.project_id
                                       AND cr.claim_id = c.claim_id AND cr.revision = c.current_revision
         CROSS JOIN LATERAL (SELECT (engram._coverage(query_lexemes, cr.search_tsv)
                                     + CASE WHEN cr.identifiers && query_tokens THEN 1 ELSE 0 END)::double precision AS score OFFSET 0) AS measured
         WHERE c.workspace_id = scope.workspace_id AND c.project_id = this_project
           AND cr.claim_status NOT IN ('withdrawn', 'superseded') AND cr.valid_during @> pg_catalog.now()
           AND ((prefilter IS NOT NULL AND cr.search_tsv @@ prefilter) OR cr.identifiers && query_tokens)
           AND measured.score > 0
         ORDER BY measured.score DESC, cr.recorded_at DESC LIMIT 30) AS best), '[]'::jsonb);
    hits := hits || coalesce((
      SELECT pg_catalog.jsonb_agg(best.item) FROM (
        SELECT pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object(
                 'record', 'case', 'project_title', title, 'is_current_project', this_project = scope.project_id,
                 'status', wc.case_state, 'summary', wc.case_title, 'next_step', pg_catalog.left(wc.next_step, 300),
                 'recorded_at', wc.updated_at, 'score', measured.score)) AS item
          FROM engram.work_case wc
         CROSS JOIN LATERAL (SELECT engram._coverage(query_lexemes, wc.search_tsv)::double precision AS score OFFSET 0) AS measured
         WHERE wc.workspace_id = scope.workspace_id AND wc.project_id = this_project
           AND prefilter IS NOT NULL AND wc.search_tsv @@ prefilter AND measured.score > 0
         ORDER BY measured.score DESC, wc.updated_at DESC LIMIT 30) AS best), '[]'::jsonb);
    -- The closing messages of the newest sessions. There is no index on
    -- recorded text, so the number looked at is kept small.
    hits := hits || coalesce((
      SELECT pg_catalog.jsonb_agg(best.item) FROM (
        SELECT pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object(
                 'record', 'session', 'project_title', title, 'is_current_project', this_project = scope.project_id,
                 'status', CASE WHEN said.ended_at IS NULL THEN 'open' ELSE 'ended' END,
                 'summary', CASE WHEN pg_catalog.length(said.message) > 400 THEN '…' || pg_catalog.right(said.message, 400) ELSE said.message END,
                 'session_id', said.session_id, 'recorded_at', said.occurred_at,
                 'label', 'closing message of an agent session, not reviewed',
                 'score', measured.score)) AS item
          FROM (SELECT s.session_id, s.ended_at, closing.occurred_at, closing.message
                  FROM (SELECT recent.* FROM engram.agent_session recent
                         WHERE recent.workspace_id = scope.workspace_id AND recent.project_id = this_project
                           AND recent.last_event_at > greatest(cutoff, pg_catalog.now() - interval '14 days')
                         ORDER BY recent.last_event_at DESC LIMIT 20) AS s
                 CROSS JOIN LATERAL (
                       SELECT se.occurred_at, coalesce(se.detail ->> 'last_message', se.summary) AS message
                         FROM engram.session_event se
                        WHERE se.workspace_id = s.workspace_id AND se.project_id = s.project_id AND se.session_id = s.session_id
                          AND se.event_kind = 'turn_ended' AND se.occurred_at > cutoff
                        ORDER BY se.client_seq DESC LIMIT 1) AS closing
                 WHERE EXISTS (SELECT 1 FROM engram.session_event asked
                                WHERE asked.workspace_id = s.workspace_id AND asked.project_id = s.project_id
                                  AND asked.session_id = s.session_id AND asked.event_kind = 'prompt')) AS said
         CROSS JOIN LATERAL (SELECT engram._coverage(query_lexemes, pg_catalog.to_tsvector('english'::regconfig, said.message))::double precision AS score OFFSET 0) AS measured
         WHERE measured.score > 0
         ORDER BY measured.score DESC, said.occurred_at DESC LIMIT 10) AS best), '[]'::jsonb);
  END LOOP;
  PERFORM engram._end_cross_project_read(scope);
  RETURN pg_catalog.jsonb_build_object('results', (
      SELECT coalesce(pg_catalog.jsonb_agg(ordered.item - 'score' ORDER BY ordered.place), '[]'::jsonb)
        FROM (SELECT h.item, pg_catalog.row_number() OVER (ORDER BY (h.item ? 'label'), (h.item ->> 'score')::double precision DESC,
                                                                    (h.item ->> 'recorded_at')::timestamptz DESC) AS place
                FROM pg_catalog.jsonb_array_elements(hits) AS h(item)) AS ordered
       WHERE ordered.place <= result_limit),
    'projects_searched', pg_catalog.cardinality(readable), 'content_is_data', true);
EXCEPTION WHEN invalid_text_representation OR numeric_value_out_of_range THEN
  RAISE EXCEPTION 'pgengram: limit is malformed' USING ERRCODE = 'PE006';
END $$;
COMMENT ON FUNCTION engram.search_projects(uuid, uuid, jsonb) IS 'For an agent login of a personal workspace whose owner allows it: claims in force and cases that match the query in any automatic project of the workspace, labelled with their project, and the closing messages of recent sessions; what nobody reviewed comes last. No evidence, session steps or history. PE003 otherwise.';

RESET ROLE;

SET LOCAL ROLE pgengram_owner;
REVOKE CREATE ON SCHEMA engram FROM pgengram_exec;
RESET ROLE;
