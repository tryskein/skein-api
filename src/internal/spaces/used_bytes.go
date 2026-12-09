package spaces

// UsedBytesExpr is the SQL expression of the bytes the space whose id is
// the SQL expression spaceID uses: its storage counter plus the charges of
// import snapshots that are recorded but not yet moved to the counter
// (import_storage_reservations.charged). Every reading of the storage of a
// space — its quota, its display — uses it, so a charge counts from the
// commit of its snapshot, whether or not it has been moved yet.
func UsedBytesExpr(spaceID string) string {
	return `(COALESCE((SELECT u.bytes FROM space_storage_usage u WHERE u.space_id = ` + spaceID + `), 0)
       + COALESCE((SELECT sum(r.bytes) FROM import_storage_reservations r
                    WHERE r.space_id = ` + spaceID + ` AND r.charged), 0))::bigint`
}
