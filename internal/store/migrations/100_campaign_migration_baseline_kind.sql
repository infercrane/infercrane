-- A migration campaign's baseline kind, recorded when the campaign is
-- created from the binding its baseline was checked against: closed_api for
-- a closed API behind an external binding, deployment for an open model the
-- endpoint already serves. It is NULL for every other campaign, and for a
-- migration campaign created before it was recorded, whose baseline kind is
-- then unknown: the binding it named may have changed since.
ALTER TABLE optimization_campaigns
    ADD COLUMN migration_baseline_kind TEXT
    CHECK (migration_baseline_kind IN ('closed_api','deployment'));
