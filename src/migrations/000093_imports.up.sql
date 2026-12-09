-- 000093_imports - storage of the issue-tree import (skein_import).
--
-- Every table of the feature is created here; the code that reads and writes
-- them arrives later. Project rows are referenced without a cascade, like the
-- other project tables: deleting a space removes the import rows of its
-- projects through the explicit list in spaces/delete.go#deleteProjects. The
-- tables that belong to one import record, upload or snapshot go with it
-- (ON DELETE CASCADE).
--
-- 1. imports - the import record: one per accepted import of a manifest into
--    a project. At most one record per (project, import_id) is running,
--    succeeded or partial (these states hold the import id); failed records
--    stay beside it for their report. It keeps the sha256 of the applied
--    bytes, the write options, the identity of the original call (user, key,
--    holder of the call), the defaults resolved at acceptance, the token of the
--    current executor and the pass number.
-- 2. import_leases - the executor's lease of a running record. The long write
--    transaction never touches it: the executor renews it in short
--    transactions and proves the lease when it commits.
-- 3. import_items, import_edges - the state of each manifest item (planned
--    issue id, pending / applied / failed) and of each edge, including the
--    edge a closed item draws to its close target. The issue id has no
--    foreign key: people may delete an imported issue.
-- 4. import_unit_contributions - what a committed unit adds to the outcome of
--    its pass (created issues, summary recipients, warnings), read by the
--    transaction that terminates the pass.
-- 5. import_attempts - a call with a file that did not become a record
--    (rejected, dry run), with its report and expiry. Project and import id
--    (the key of a repeat) are NULL when the file was not parsed that far;
--    owner_project_id keeps the project the attempt belongs to.
-- 6. import_uploads - uploads of both paths: to a project (kind project) and
--    as a pending attachment of an issue (kind attachment). State, upload
--    object key, digest of the descriptor token, the signed form, the key and
--    sha256 of the pinned copy, and their deadlines.
-- 7. import_pin_attempts - each attempt to pin an upload writes its own copy
--    and moves writing -> written -> won / lost / abandoned; at most one
--    attempt of an upload wins. import_object_sweep - object keys left for the
--    sweeper, without foreign keys.
-- 8. import_result_snapshots - the immutable result snapshot of each terminal
--    pass of a record. import_renderings - the document rendered for a reader,
--    stored once per (snapshot or attempt report, digest of the rendering).
--    import_result_tokens - short-lived result tokens, stored as digests, each
--    pointing to one rendering.
-- 9. import_file_calls - log of import calls carrying a file, per user (the
--    hourly limit). import_report_slots - per-user slots that bound the number
--    of reports held. import_storage_reservations - space quota reserved for
--    the snapshot of a pass before the pass starts.

CREATE TABLE imports (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id       uuid        NOT NULL REFERENCES projects(id),
    import_id        text        NOT NULL CHECK (import_id ~ '^[A-Za-z0-9._:-]{1,64}$'),
    sha256           bytea       NOT NULL CHECK (octet_length(sha256) = 32),
    atomic           text        NOT NULL CHECK (atomic IN ('all', 'per-node')),
    dup_check        text        NOT NULL CHECK (dup_check IN ('off', 'warn')),
    call_kind        text        NOT NULL
                                 CHECK (call_kind IN ('human', 'agent_directed', 'agent_autonomous', 'api')),
    state            text        NOT NULL CHECK (state IN ('running', 'succeeded', 'partial', 'failed')),
    created_by       uuid        NOT NULL REFERENCES users(id),
    api_key_id       uuid        REFERENCES api_keys(id) ON DELETE SET NULL,
    actor_session_id text        NOT NULL CHECK (actor_session_id <> ''),
    defaults         jsonb       NOT NULL,
    executor_token   uuid,
    pass_no          integer     NOT NULL DEFAULT 1 CHECK (pass_no >= 1),
    accepted_at      timestamptz NOT NULL DEFAULT now(),
    finished_at      timestamptz,
    CONSTRAINT imports_running_has_executor
        CHECK (state <> 'running' OR executor_token IS NOT NULL),
    -- INV-18: only a per-node import ends partially.
    CONSTRAINT imports_partial_is_per_node
        CHECK (state <> 'partial' OR atomic = 'per-node')
);

-- INV-18: running, succeeded and partial hold the import id; failed frees it.
CREATE UNIQUE INDEX idx_imports_holding ON imports (project_id, import_id)
    WHERE state IN ('running', 'succeeded', 'partial');
-- The newest failed record of a free import id (its report, INV-25).
CREATE INDEX idx_imports_project_import ON imports (project_id, import_id, accepted_at DESC);
CREATE INDEX idx_imports_running ON imports (accepted_at) WHERE state = 'running';

COMMENT ON TABLE imports IS
    'Import records of skein_import: one per accepted import; running, succeeded and partial hold (project_id, import_id).';
COMMENT ON COLUMN imports.import_id IS
    'The importId of the manifest, compared byte for byte.';
COMMENT ON COLUMN imports.sha256 IS
    'sha256 of the manifest bytes the record applies.';
COMMENT ON COLUMN imports.call_kind IS
    'The kind of the original call, the default kind of the items.';
COMMENT ON COLUMN imports.api_key_id IS
    'Key of the original call; the write authority is re-checked against its grant before each write transaction.';
COMMENT ON COLUMN imports.actor_session_id IS
    'Holder of the original call (INV-30): the MCP session id, or for the public REST API the REST holder api:<keyId>[:<workerId>].';
COMMENT ON COLUMN imports.defaults IS
    'Defaults resolved at acceptance (assignee, foreign ancestor rule, review flag, kind); every pass applies them.';
COMMENT ON COLUMN imports.executor_token IS
    'Token of the executor of the current pass; the fencing statement of a commit compares it.';
COMMENT ON COLUMN imports.pass_no IS
    'Number of the current or last pass.';

CREATE TABLE import_leases (
    import_record_id uuid        PRIMARY KEY REFERENCES imports(id) ON DELETE CASCADE,
    token            uuid        NOT NULL,
    expires_at       timestamptz NOT NULL,
    end_errors       jsonb
);

CREATE INDEX idx_import_leases_expires ON import_leases (expires_at);

COMMENT ON TABLE import_leases IS
    'Lease of the executor of a running import; renewed by short transactions, removed by terminalization.';
COMMENT ON COLUMN import_leases.end_errors IS
    'Findings the live executor gave up its lease with (the execution limit, a refusal, a stop); the terminalization by another process ends the import with them. NULL: the executor stopped without a known cause.';

CREATE TABLE import_items (
    import_record_id uuid          NOT NULL REFERENCES imports(id) ON DELETE CASCADE,
    item_index       integer       NOT NULL CHECK (item_index >= 0),
    item_key         text          NOT NULL,
    planned_issue_id varchar(1000),
    state            text          NOT NULL DEFAULT 'pending'
                                   CHECK (state IN ('pending', 'applied', 'failed')),
    error_code       text,
    PRIMARY KEY (import_record_id, item_index),
    UNIQUE (import_record_id, item_key),
    CONSTRAINT import_items_failed_has_code
        CHECK ((state = 'failed') = (error_code IS NOT NULL))
);

COMMENT ON TABLE import_items IS
    'State of each manifest item of an import record; planned_issue_id has no foreign key (people may delete the issue).';

CREATE TABLE import_edges (
    import_record_id uuid    NOT NULL REFERENCES imports(id) ON DELETE CASCADE,
    origin           text    NOT NULL CHECK (origin IN ('edge', 'close_target')),
    position         integer NOT NULL CHECK (position >= 0),
    state            text    NOT NULL DEFAULT 'waiting'
                             CHECK (state IN ('waiting', 'written', 'refused')),
    error_code       text,
    PRIMARY KEY (import_record_id, origin, position),
    CONSTRAINT import_edges_refused_has_code
        CHECK ((state = 'refused') = (error_code IS NOT NULL))
);

COMMENT ON TABLE import_edges IS
    'State of each edge of an import record: origin edge is the index in edges[], origin close_target the index of the closed item in items[].';

CREATE TABLE import_unit_contributions (
    import_record_id uuid        NOT NULL REFERENCES imports(id) ON DELETE CASCADE,
    pass_no          integer     NOT NULL CHECK (pass_no >= 1),
    unit_index       integer     NOT NULL CHECK (unit_index >= 0),
    contribution     jsonb       NOT NULL,
    committed_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (import_record_id, pass_no, unit_index)
);

COMMENT ON TABLE import_unit_contributions IS
    'What a committed unit adds to the outcome of its pass; read by the terminalization of the pass.';

CREATE TABLE import_uploads (
    id                      uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    kind                    text        NOT NULL CHECK (kind IN ('project', 'attachment')),
    project_id              uuid        NOT NULL REFERENCES projects(id),
    attachment_id           uuid        REFERENCES attachments(id) ON DELETE SET NULL,
    created_by              uuid        NOT NULL REFERENCES users(id),
    filename                text        NOT NULL,
    size_bytes              bigint      NOT NULL CHECK (size_bytes > 0),
    state                   text        NOT NULL DEFAULT 'waiting'
                                        CHECK (state IN ('waiting', 'pinned', 'used', 'expired')),
    upload_key              text        NOT NULL UNIQUE,
    descriptor_token_digest bytea       NOT NULL UNIQUE,
    form                    jsonb       NOT NULL,
    snapshot_key            text,
    snapshot_sha256         bytea       CHECK (snapshot_sha256 IS NULL OR octet_length(snapshot_sha256) = 32),
    import_record_id        uuid        REFERENCES imports(id) ON DELETE CASCADE,
    created_at              timestamptz NOT NULL DEFAULT now(),
    form_expires_at         timestamptz NOT NULL,
    pinned_at               timestamptz,
    retry_until             timestamptz,
    CONSTRAINT import_uploads_project_kind_has_no_attachment
        CHECK (kind = 'attachment' OR attachment_id IS NULL),
    CONSTRAINT import_uploads_pinned_has_snapshot
        CHECK (state NOT IN ('pinned', 'used')
               OR (snapshot_key IS NOT NULL AND snapshot_sha256 IS NOT NULL
                   AND pinned_at IS NOT NULL AND retry_until IS NOT NULL)),
    CONSTRAINT import_uploads_used_has_record
        CHECK (state <> 'used' OR import_record_id IS NOT NULL)
);

CREATE INDEX idx_import_uploads_waiting ON import_uploads (created_by, project_id) WHERE state = 'waiting';
CREATE INDEX idx_import_uploads_created ON import_uploads (created_at);
CREATE INDEX idx_import_uploads_attachment ON import_uploads (attachment_id) WHERE attachment_id IS NOT NULL;
CREATE INDEX idx_import_uploads_record ON import_uploads (import_record_id) WHERE import_record_id IS NOT NULL;

COMMENT ON TABLE import_uploads IS
    'Uploads of import manifests: kind project (no issue) and kind attachment (a pending attachment of an issue).';
COMMENT ON COLUMN import_uploads.state IS
    'waiting -> pinned -> used; waiting -> expired by age only.';
COMMENT ON COLUMN import_uploads.upload_key IS
    'Object key the signed form writes to.';
COMMENT ON COLUMN import_uploads.descriptor_token_digest IS
    'Digest of the descriptor token; the token itself is never stored.';
COMMENT ON COLUMN import_uploads.form IS
    'The signed POST form, kept only for the descriptor.';
COMMENT ON COLUMN import_uploads.snapshot_key IS
    'Object key of the winning pinned copy.';
COMMENT ON COLUMN import_uploads.retry_until IS
    'End of the retry window R counted from pinning.';

CREATE TABLE import_attempts (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id       uuid        REFERENCES projects(id),
    import_id        text        CHECK (import_id IS NULL OR import_id ~ '^[A-Za-z0-9._:-]{1,64}$'),
    owner_project_id uuid        REFERENCES projects(id),
    upload_id        uuid        REFERENCES import_uploads(id) ON DELETE SET NULL,
    created_by       uuid        NOT NULL REFERENCES users(id),
    state            text        NOT NULL CHECK (state IN ('rejected', 'dry_run')),
    report           jsonb       NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    expires_at       timestamptz NOT NULL,
    CONSTRAINT import_attempts_key_whole
        CHECK ((project_id IS NULL) = (import_id IS NULL)),
    CONSTRAINT import_attempts_keyed_has_owner
        CHECK (project_id IS NULL OR owner_project_id IS NOT NULL)
);

CREATE INDEX idx_import_attempts_key ON import_attempts (project_id, import_id, created_by, created_at DESC)
    WHERE project_id IS NOT NULL;
CREATE INDEX idx_import_attempts_upload ON import_attempts (upload_id, created_at DESC) WHERE upload_id IS NOT NULL;
CREATE INDEX idx_import_attempts_expires ON import_attempts (expires_at);
CREATE INDEX idx_import_attempts_owner ON import_attempts (owner_project_id) WHERE owner_project_id IS NOT NULL;

COMMENT ON TABLE import_attempts IS
    'Calls with a file that did not become an import record (rejected, dry run): report and expiry; project and import_id are NULL when not parsed.';
COMMENT ON COLUMN import_attempts.owner_project_id IS
    'Project the attempt belongs to: the project of its upload, else the parsed project of the manifest; NULL when there is no upload and the file was not parsed to a project. Never cleared with the key or upload_id; deleting a project or space removes the attempts by this column.';

CREATE TABLE import_pin_attempts (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    upload_id        uuid        NOT NULL REFERENCES import_uploads(id) ON DELETE CASCADE,
    object_key       text        NOT NULL UNIQUE,
    state            text        NOT NULL DEFAULT 'writing'
                                 CHECK (state IN ('writing', 'written', 'won', 'lost', 'abandoned')),
    deadline         timestamptz NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    state_changed_at timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX idx_import_pin_attempts_won ON import_pin_attempts (upload_id) WHERE state = 'won';
CREATE INDEX idx_import_pin_attempts_open ON import_pin_attempts (deadline) WHERE state IN ('writing', 'written');
CREATE INDEX idx_import_pin_attempts_settled ON import_pin_attempts (state_changed_at) WHERE state IN ('lost', 'abandoned');

COMMENT ON TABLE import_pin_attempts IS
    'Attempts to pin an upload, each with its own copy; the object of a lost or abandoned attempt is deleted only after that transition.';

CREATE TABLE import_object_sweep (
    object_key  text        PRIMARY KEY,
    enqueued_at timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE import_object_sweep IS
    'Object keys of import rows already deleted (space deletion), left for the sweeper; no foreign keys.';

CREATE TABLE import_result_snapshots (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    import_record_id uuid        NOT NULL REFERENCES imports(id) ON DELETE CASCADE,
    pass_no          integer     NOT NULL CHECK (pass_no >= 1),
    document         jsonb       NOT NULL,
    size_bytes       bigint      NOT NULL CHECK (size_bytes >= 0),
    created_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (import_record_id, pass_no)
);

COMMENT ON TABLE import_result_snapshots IS
    'Immutable result snapshot of each terminal pass of an import record; the last one is what a repeat returns.';
COMMENT ON COLUMN import_result_snapshots.size_bytes IS
    'octet_length of the document, charged to the space quota.';

CREATE TABLE import_renderings (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    snapshot_id uuid        REFERENCES import_result_snapshots(id) ON DELETE CASCADE,
    attempt_id  uuid        REFERENCES import_attempts(id) ON DELETE CASCADE,
    digest      bytea       NOT NULL CHECK (octet_length(digest) = 32),
    document    jsonb       NOT NULL,
    size_bytes  bigint      NOT NULL CHECK (size_bytes >= 0),
    created_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT import_renderings_one_source
        CHECK ((snapshot_id IS NULL) <> (attempt_id IS NULL))
);

CREATE UNIQUE INDEX idx_import_renderings_snapshot ON import_renderings (snapshot_id, digest)
    WHERE snapshot_id IS NOT NULL;
CREATE UNIQUE INDEX idx_import_renderings_attempt ON import_renderings (attempt_id, digest)
    WHERE attempt_id IS NOT NULL;

COMMENT ON TABLE import_renderings IS
    'Result file or report rendered for a reader: one row per (snapshot or attempt report, digest of the rendered document).';

CREATE TABLE import_result_tokens (
    token_digest bytea       PRIMARY KEY,
    rendering_id uuid        NOT NULL REFERENCES import_renderings(id) ON DELETE CASCADE,
    user_id      uuid        NOT NULL REFERENCES users(id),
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL
);

CREATE INDEX idx_import_result_tokens_rendering ON import_result_tokens (rendering_id);
CREATE INDEX idx_import_result_tokens_expires ON import_result_tokens (expires_at);

COMMENT ON TABLE import_result_tokens IS
    'Short-lived result tokens, stored as digests; each reads one rendering for one user until expires_at.';

CREATE TABLE import_file_calls (
    id        bigserial   PRIMARY KEY,
    user_id   uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    called_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_import_file_calls_user ON import_file_calls (user_id, called_at);
CREATE INDEX idx_import_file_calls_called ON import_file_calls (called_at);

COMMENT ON TABLE import_file_calls IS
    'Import calls carrying a file, per user: the sliding hourly limit shared by MCP and REST.';

CREATE TABLE import_report_slots (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id          uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    state            text        NOT NULL DEFAULT 'admitted'
                                 CHECK (state IN ('admitted', 'record', 'report')),
    deadline         timestamptz,
    import_record_id uuid        REFERENCES imports(id) ON DELETE CASCADE,
    attempt_id       uuid        REFERENCES import_attempts(id) ON DELETE CASCADE,
    created_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT import_report_slots_admitted_has_deadline
        CHECK (state <> 'admitted' OR deadline IS NOT NULL),
    CONSTRAINT import_report_slots_record_has_record
        CHECK (state <> 'record' OR import_record_id IS NOT NULL),
    CONSTRAINT import_report_slots_report_has_source
        CHECK (state <> 'report' OR import_record_id IS NOT NULL OR attempt_id IS NOT NULL)
);

CREATE INDEX idx_import_report_slots_user ON import_report_slots (user_id);
CREATE INDEX idx_import_report_slots_deadline ON import_report_slots (state, deadline);

COMMENT ON TABLE import_report_slots IS
    'Per-user slots bounding the reports held (INV-25): admitted until the deadline, then held by a record or a report, or freed.';

CREATE TABLE import_storage_reservations (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    space_id         uuid        NOT NULL REFERENCES spaces(id),
    import_record_id uuid        NOT NULL REFERENCES imports(id) ON DELETE CASCADE,
    pass_no          integer     NOT NULL CHECK (pass_no >= 1),
    bytes            bigint      NOT NULL CHECK (bytes > 0),
    created_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (import_record_id, pass_no)
);

CREATE INDEX idx_import_storage_reservations_space ON import_storage_reservations (space_id);

COMMENT ON TABLE import_storage_reservations IS
    'Space quota reserved for the result snapshot of a pass before the pass starts; removed by its terminalization.';
