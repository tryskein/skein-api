-- 000093_imports (down) - drops every table of the issue-tree import:
-- import records with their leases, item and edge states, unit contributions,
-- result snapshots, renderings and result tokens; attempts and their reports;
-- uploads, pin attempts and the object sweep queue; the call log, report slots
-- and storage reservations. Imported issues, edges and attachments stay. Objects
-- under the imports/ prefix in the object store are not removed by the rollback.
-- The space usage charged for result snapshots and for the renderings of
-- snapshots is given back before the tables go (UPDATE of space_storage_usage
-- below), so the counter again equals the confirmed attachments of the space.

UPDATE space_storage_usage u
   SET bytes = GREATEST(u.bytes - c.bytes, 0), updated_at = now()
  FROM (SELECT p.space_id, sum(x.bytes)::bigint AS bytes
          FROM (SELECT s.import_record_id, s.size_bytes AS bytes
                  FROM import_result_snapshots s
                UNION ALL
                SELECT s.import_record_id, r.size_bytes
                  FROM import_renderings r
                  JOIN import_result_snapshots s ON s.id = r.snapshot_id) x
          JOIN imports i ON i.id = x.import_record_id
          JOIN projects p ON p.id = i.project_id
         GROUP BY p.space_id) c
 WHERE u.space_id = c.space_id;

DROP TABLE IF EXISTS import_storage_reservations;
DROP TABLE IF EXISTS import_report_slots;
DROP TABLE IF EXISTS import_file_calls;
DROP TABLE IF EXISTS import_result_tokens;
DROP TABLE IF EXISTS import_renderings;
DROP TABLE IF EXISTS import_result_snapshots;
DROP TABLE IF EXISTS import_object_sweep;
DROP TABLE IF EXISTS import_pin_attempts;
DROP TABLE IF EXISTS import_attempts;
DROP TABLE IF EXISTS import_uploads;
DROP TABLE IF EXISTS import_unit_contributions;
DROP TABLE IF EXISTS import_edges;
DROP TABLE IF EXISTS import_items;
DROP TABLE IF EXISTS import_leases;
DROP TABLE IF EXISTS imports;
