-- 000095_import_plan_structure (down) — sk-720.
--
-- Drops: imports.root_parent_id and imports.warnings, the parent and close-target columns of
-- import_items and the source, target, type and gate columns of
-- import_edges, with their constraints, and every row of import_edges: an
-- edge row means nothing without its ends, and the up migration adds its
-- columns to an empty table. Records accepted after the up migration lose
-- the structure their snapshots are built from: a running record can then
-- be terminalized only by a process of the newer version, and a snapshot
-- built after up again reports no edges for a record accepted before the
-- rollback.

DELETE FROM import_edges;

ALTER TABLE import_edges
    DROP CONSTRAINT import_edges_one_target,
    DROP CONSTRAINT import_edges_one_source,
    DROP COLUMN gate,
    DROP COLUMN type,
    DROP COLUMN to_id,
    DROP COLUMN to_key,
    DROP COLUMN from_id,
    DROP COLUMN from_key;

ALTER TABLE import_items
    DROP CONSTRAINT import_items_one_close_target,
    DROP COLUMN close_target_id,
    DROP COLUMN close_target_key,
    DROP COLUMN close_outcome,
    DROP COLUMN parent_key;

ALTER TABLE imports DROP COLUMN warnings, DROP COLUMN root_parent_id;
