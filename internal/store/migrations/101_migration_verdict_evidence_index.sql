-- A graded check row is joined to the verdict recorded with it by the
-- evidence digest the verdict's signed payload names
-- (candidate_evidence_digest), when a deployment's quality evidence is
-- listed. The index keeps that lookup from reading every verdict of the
-- tenant on each listing.
CREATE INDEX migration_quality_verdicts_candidate_evidence_idx
    ON migration_quality_verdicts (tenant_id, ((payload_json::jsonb ->> 'candidate_evidence_digest')));
