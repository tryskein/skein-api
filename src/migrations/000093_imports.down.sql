-- 000093_imports (down) - drops every table of the issue-tree import:
-- import records with their leases, item and edge states, unit contributions,
-- result snapshots, renderings and result tokens; attempts and their reports;
-- uploads, pin attempts and the object sweep queue; the call log, report slots
-- and storage reservations. Imported issues, edges and attachments stay. Objects
-- under the imports/ prefix in the object store are not removed by the rollback.
-- Space usage charged for snapshots and renderings is not given back.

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
