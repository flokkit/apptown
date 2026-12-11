package dbschema

import "testing"

// Old bindings have no label to migrate. Preserve their engine evidence and
// leave volume_id empty so admission requires the operator's labelling step.
func TestMigration250ReplacesVolumeTimestampWithEmptyLabelIdentity(t *testing.T) {
	db := releaseDB(t)
	ctx := t.Context()
	i := migrationIndex(t, 250)
	if _, err := applyMigrations(ctx, db, migrations[:i]); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: historical rows cannot be produced by the current owner,
	// which requires a volume ID before establishing a binding.
	for _, query := range []string{
		`INSERT INTO projects(id,slug,name,serving_label,created_at) VALUES ('01900000-0000-7000-8000-000000000001','volume-test','Volume test','volume-test',now())`,
		`INSERT INTO deployments(id,project_id,name,updated_at,protected) VALUES ('01900000-0000-7000-8000-000000000002','01900000-0000-7000-8000-000000000001','main',now(),false)`,
		`INSERT INTO deployment_storage_bindings(id,deployment_id,need,volume,data_path,declared_image,image_id,repo_digest,volume_created,volume_driver,origin,recorded_at) VALUES ('01900000-0000-7000-8000-000000000003','01900000-0000-7000-8000-000000000002','postgres','pg','/data','postgres:17','sha256:engine','digest','2026-01-01T00:00:00Z','local','observed',now())`,
	} {
		if _, err := db.SQL().ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := applyMigrations(ctx, db, migrations[:i+1]); err != nil {
		t.Fatal(err)
	}
	var id, image, origin string
	if err := db.SQL().QueryRowContext(ctx, `SELECT volume_id,image_id,origin FROM deployment_storage_bindings`).Scan(&id, &image, &origin); err != nil {
		t.Fatal(err)
	}
	if id != "" || image != "sha256:engine" || origin != "observed" {
		t.Fatalf("changed evidence: %q %q %q", id, image, origin)
	}
	var old int
	if err := db.SQL().QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='deployment_storage_bindings' AND column_name IN ('volume_created','volume_driver')`).Scan(&old); err != nil || old != 0 {
		t.Fatalf("old identity columns: %d, %v", old, err)
	}
}
