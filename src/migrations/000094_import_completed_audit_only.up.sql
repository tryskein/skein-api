-- 000094_import_completed_audit_only — sk-720 (R-11, R-12, INV-26, INV-31).
--
-- WHAT IT DOES:
--   1. adds the sixteenth value `import_summary` to the closed set
--      user_notification_reason_prefs.reason (the registry
--      internal/notifications/reasons.go#ReasonKeyImportSummary): one
--      summary push per import pass to each assignee of the issues the pass
--      created, other than the caller. Preference rows are not seeded: a
--      missing row is read as the registry default (as for 000083);
--   2. replaces notif_classify with revision 4: the same signature and body
--      as revision 3 (000051), with `import.completed` added to the
--      journal-only set. Without it the SQL classifier would answer
--      `unmapped` for the new type while notifications.Classify answers
--      `audit_only`. The signature does not change, so CREATE OR REPLACE
--      replaces the function and creates no overload;
--   3. creates import_summaries: what the summary push of one notification
--      row says (how many issues, in how many nodes, the node when there is
--      one). The push tract reads it only after re-checking that the
--      recipient still sees the project.
--
-- The CHECK, the Go registry and the SQL classifier are copies of one list;
-- they are compared by migrations_test.go#TestMigration000039_CheckConstraintMatchesRegistry
-- and migration_000041_test.go#TestMigration000041_AuditOnlySetMatchesRuntime,
-- so this migration ships in the commit that changes the registry.

-- ---------------------------------------------------------------------------
-- 1. The sixteenth value in the closed set of reasons
-- ---------------------------------------------------------------------------
--
-- The list is written out in full: a CHECK in Postgres is replaced, not extended.
ALTER TABLE user_notification_reason_prefs
    DROP CONSTRAINT user_notification_reason_prefs_reason_check;

ALTER TABLE user_notification_reason_prefs
    ADD CONSTRAINT user_notification_reason_prefs_reason_check
        CHECK (reason IN (
            'assignment',
            'accepted',
            'delegated_status',
            'reminder',
            'mention',
            'issue_created',
            'comment',
            'attachment',
            'reparent',
            'auto_unclaim',
            'other_edits',
            'unaccepted_reminder',
            'review_reminder',
            'outcome_changed',
            'space_invitation',
            'import_summary'
        ));

-- ---------------------------------------------------------------------------
-- 2. notif_classify, revision 4
-- ---------------------------------------------------------------------------

CREATE OR REPLACE FUNCTION notif_classify(
    p_event_type          text,
    p_changed_fields      text[],
    p_explicit_accept     boolean,
    p_stale_lock_release  boolean,
    p_is_subscriber       boolean,
    p_is_new_assignee     boolean,
    p_is_assignee         boolean,
    p_is_creator          boolean,
    p_is_actor            boolean,
    p_is_mentioned        boolean,
    p_is_reminder_owner   boolean,
    p_is_digest_recipient boolean,
    p_outcome_changed     boolean
) RETURNS notif_classification
LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE
AS $fn$
DECLARE
    -- A closed list of types that live ONLY as journal records. Deliberately duplicates
    -- notifications.auditOnlyEventTypes: the migration does not call application
    -- code. Equality of the two copies is checked by a test, not by
    -- vigilance. `issue.outcome_changed` is NOT here and must not be:
    -- it is an ordinary public type with a reason and an addressee.
    -- `import.completed` (revision 4, sk-720) IS here: the summaries of an
    -- import pass are written by its producer (direct-writer reason
    -- import_summary), the fan-out has nothing to deliver for it.
    audit_only  CONSTANT text[] := ARRAY[
        'issue.claimed', 'issue.closed', 'issue.archived',
        'dependency.created', 'dependency.deleted',
        'issue.assigned', 'issue.priority_changed', 'issue.field_changed',
        'issue.label_added', 'issue.label_removed', 'issue.components_changed',
        'issue.commits_attached', 'issue.pinned', 'issue.unpinned',
        'issue.delegation_dropped', 'issue.delegation_resumed',
        'review.marked', 'review.flag_changed',
        'comment.edited', 'comment.deleted', 'attachment.removed',
        'reminder.set', 'reminder.snoozed', 'reminder.dismissed',
        'project.created', 'project.updated', 'project.archived',
        'project.unarchived', 'project.field_changed', 'project.alias_added',
        'project.alias_removed', 'project.repo_added', 'project.repo_removed',
        'project.repo_updated', 'project.member_added', 'project.member_removed',
        'project.member_role_changed',
        'component.created', 'component.updated', 'component.archived',
        'component.unarchived', 'component.field_changed',
        'user.created', 'user.updated', 'user.field_changed',
        'user.deactivated', 'user.reactivated', 'user.password_changed',
        'import.completed'
    ];
    fields      text[]  := COALESCE(p_changed_fields, '{}'::text[]);
    subscriber  boolean := COALESCE(p_is_subscriber, false);
    new_assign  boolean := COALESCE(p_is_new_assignee, false);
    creator     boolean := COALESCE(p_is_creator, false);
    mentioned   boolean := COALESCE(p_is_mentioned, false);
    rem_owner   boolean := COALESCE(p_is_reminder_owner, false);
    digest_to   boolean := COALESCE(p_is_digest_recipient, false);
    outcome_chg boolean := COALESCE(p_outcome_changed, false);
    candidates  text[]  := '{}'::text[];
    best        text;
    best_prio   int     := -1;
    cand        text;
    prio        int;
    fld_assignee boolean;
    fld_priority boolean;
BEGIN
    IF p_event_type = ANY (audit_only) THEN
        RETURN ROW('audit_only', NULL)::notif_classification;
    END IF;

    CASE p_event_type
        WHEN 'issue.created' THEN
            IF new_assign THEN candidates := candidates || 'assignment'::text;    END IF;
            IF subscriber THEN candidates := candidates || 'issue_created'::text; END IF;

        WHEN 'issue.updated' THEN
            -- Exactly two edit fields carry a delivery path: assignee and priority.
            -- An edit of any other field lives in the journal, and that is not a refusal.
            fld_assignee := 'assignee' = ANY (fields);
            fld_priority := 'priority' = ANY (fields);
            IF NOT fld_assignee AND NOT fld_priority THEN
                RETURN ROW('audit_only', NULL)::notif_classification;
            END IF;
            IF fld_assignee AND (new_assign OR subscriber) THEN
                candidates := candidates || 'assignment'::text;
            END IF;
            IF fld_priority AND subscriber THEN
                candidates := candidates || 'other_edits'::text;
            END IF;

        WHEN 'issue.status_changed' THEN
            -- R-7: a close that INCIDENTALLY changed the outcome leaves the author exactly
            -- one notification — about the outcome change. The check goes BEFORE the general
            -- branch, because the general one reads "subscriber OR author", and the author
            -- of their own issue would enter it as a subscriber.
            IF outcome_chg AND creator THEN
                NULL;  -- no candidates → no_reason_for_recipient
            ELSIF subscriber OR creator THEN
                candidates := candidates || 'delegated_status'::text;
            END IF;

        WHEN 'issue.outcome_changed' THEN
            -- There is one addressee — the issue author. A subscriber is told about the same action
            -- by the status row (on a repeated close) or is told
            -- nothing (on an outcome edit).
            IF creator THEN candidates := candidates || 'outcome_changed'::text; END IF;

        WHEN 'issue.accepted' THEN
            -- An acceptance set automatically (claim, self-assignment) gets no
            -- reason: it is written only to the journal.
            IF NOT COALESCE(p_explicit_accept, false) THEN
                RETURN ROW('audit_only', NULL)::notif_classification;
            END IF;
            IF subscriber OR creator THEN candidates := candidates || 'accepted'::text; END IF;

        WHEN 'issue.unclaimed' THEN
            -- A human unlock carries no reason: the adjacent issue.status_changed has already
            -- delivered the signal, and two notifications for one action are forbidden (INV-6).
            IF NOT COALESCE(p_stale_lock_release, false) THEN
                RETURN ROW('audit_only', NULL)::notif_classification;
            END IF;
            IF subscriber THEN candidates := candidates || 'auto_unclaim'::text; END IF;

        WHEN 'issue.reparented' THEN
            IF subscriber THEN candidates := candidates || 'reparent'::text; END IF;

        WHEN 'comment.created' THEN
            IF subscriber THEN candidates := candidates || 'comment'::text; END IF;

        WHEN 'attachment.added' THEN
            IF subscriber THEN candidates := candidates || 'attachment'::text; END IF;

        WHEN 'comment.mention', 'issue.mention' THEN
            IF mentioned THEN candidates := candidates || 'mention'::text; END IF;

        WHEN 'reminder.rang' THEN
            IF rem_owner THEN candidates := candidates || 'reminder'::text; END IF;

        -- Reminder digests. Each has its own reason: merging categories
        -- is forbidden, and unsubscribing from one must not silence another.
        WHEN 'nudge.unaccepted_digest' THEN
            IF digest_to THEN candidates := candidates || 'unaccepted_reminder'::text; END IF;

        WHEN 'nudge.unreviewed_digest' THEN
            IF digest_to THEN candidates := candidates || 'review_reminder'::text; END IF;

        ELSE
            RETURN ROW('unmapped', NULL)::notif_classification;
    END CASE;

    IF cardinality(candidates) = 0 THEN
        RETURN ROW('no_reason_for_recipient', NULL)::notif_classification;
    END IF;

    -- When there are several candidate reasons, the more SPECIFIC one wins: "Issue assignment"
    -- outranks "Other edits" and "New issue". The scale is a copy of the registry scale; only
    -- the values that actually take part in resolving a tie are needed here.
    FOREACH cand IN ARRAY candidates LOOP
        prio := CASE cand
            WHEN 'mention'             THEN 100
            WHEN 'reminder'            THEN 100
            WHEN 'unaccepted_reminder' THEN 100
            WHEN 'review_reminder'     THEN 100
            WHEN 'assignment'          THEN 90
            WHEN 'accepted'            THEN 80
            WHEN 'outcome_changed'     THEN 75
            WHEN 'delegated_status'    THEN 70
            WHEN 'auto_unclaim'        THEN 60
            WHEN 'comment'             THEN 40
            WHEN 'attachment'          THEN 40
            WHEN 'reparent'            THEN 40
            WHEN 'other_edits'         THEN 20
            WHEN 'issue_created'       THEN 10
        END;
        IF prio > best_prio THEN
            best_prio := prio;
            best      := cand;
        END IF;
    END LOOP;

    RETURN ROW('reason', best)::notif_classification;
END
$fn$;

COMMENT ON FUNCTION notif_classify IS
    'SQL projection of the rule "event × recipient → reason", revision 4 '
    '(sk-720; revision 1 is 000041, revision 2 is 000045, revision 3 is 000051). '
    'The second copy of the algorithm notifications.Classify: equality of the '
    'copies rests on a shared corpus that both execute. Revision 4 adds '
    'import.completed to the journal-only set.';

-- ---------------------------------------------------------------------------
-- 3. What a summary push says
-- ---------------------------------------------------------------------------

CREATE TABLE import_summaries (
    notification_id bigint        PRIMARY KEY REFERENCES notifications(id) ON DELETE CASCADE,
    issue_count     integer       NOT NULL CHECK (issue_count > 0),
    node_count      integer       NOT NULL CHECK (node_count > 0),
    node_issue_id   varchar(1000) REFERENCES issues(id) ON DELETE SET NULL,
    CONSTRAINT import_summaries_node_of_one
        CHECK (node_count = 1 OR node_issue_id IS NULL)
);

CREATE INDEX idx_import_summaries_node ON import_summaries (node_issue_id)
    WHERE node_issue_id IS NOT NULL;

COMMENT ON TABLE import_summaries IS
    'The content of the import_summary push of one notification row: the number of '
    'issues the import pass assigned to the recipient, the number of nodes they are in, '
    'and the node when there is one (sk-720, INV-26).';

COMMENT ON COLUMN user_notification_reason_prefs.reason IS
    'Notification reason from the closed registry (internal/notifications/reasons.go). '
    'The sixteenth value is import_summary (sk-720): the summary push of an import pass.';
