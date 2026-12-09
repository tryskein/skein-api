-- 000095_import_plan_structure — sk-720.
--
-- The structure of the manifest a record applies, written by the
-- transaction that accepts it: the fields the result snapshot of a pass is
-- built from (INV-33), so the executor, the janitor and a repeat build it
-- the same way from the rows of the record (INV-31), without the bytes of
-- the file. Titles, descriptions and other bodies are not kept: a
-- continuation brings the same bytes again.
--
-- 1. imports.root_parent_id - root.parentId of the manifest.
-- 2. import_items - the parent key of the item and its close outcome and
--    close target (by key or by id).
-- 3. import_edges - the source key, the target (by key or by id), the type
--    and the gate of each edge; a close_target row carries the link its
--    closed item draws.

ALTER TABLE imports ADD COLUMN root_parent_id varchar(1000);

COMMENT ON COLUMN imports.root_parent_id IS
    'root.parentId of the manifest: the existing issue the top items are created under; NULL at the top of the project.';

ALTER TABLE import_items
    ADD COLUMN parent_key       text,
    ADD COLUMN close_outcome    text,
    ADD COLUMN close_target_key text,
    ADD COLUMN close_target_id  varchar(1000),
    ADD CONSTRAINT import_items_one_close_target
        CHECK (close_target_key IS NULL OR close_target_id IS NULL);

COMMENT ON COLUMN import_items.parent_key IS
    'Key of the parent item in the manifest; NULL for a top item.';
COMMENT ON COLUMN import_items.close_outcome IS
    'closeOutcome of an item imported closed; NULL otherwise.';
COMMENT ON COLUMN import_items.close_target_key IS
    'closeTarget of the item: the key of another item of the manifest.';
COMMENT ON COLUMN import_items.close_target_id IS
    'closeTargetId of the item: an existing issue.';

-- No record holds edge rows yet: the columns are NOT NULL from the start.
ALTER TABLE import_edges
    ADD COLUMN from_key text NOT NULL,
    ADD COLUMN to_key   text,
    ADD COLUMN to_id    varchar(1000),
    ADD COLUMN type     text NOT NULL,
    ADD COLUMN gate     text,
    ADD CONSTRAINT import_edges_one_target
        CHECK ((to_key IS NULL) <> (to_id IS NULL));

COMMENT ON COLUMN import_edges.from_key IS
    'Key of the item the edge starts at.';
COMMENT ON COLUMN import_edges.to_key IS
    'Key of the item of the manifest the edge points at.';
COMMENT ON COLUMN import_edges.to_id IS
    'Existing issue the edge points at.';
COMMENT ON COLUMN import_edges.type IS
    'Dependency type of the edge; for a close_target row the link of the close outcome (duplicates or supersedes).';
COMMENT ON COLUMN import_edges.gate IS
    'Gate of a waits-for edge.';
