package database

import (
	"context"
	"testing"
)

// Migration 21 adds the member home columns and media_owner. Every tile
// saved before it is the owner's and unshared, a replay changes nothing,
// and the member home and media rows behave as the gateway relies on.
func TestMigration21_MemberHomeAndMediaOwner(t *testing.T) {
	db := openDBAtVersion(t, 20)
	if _, err := db.Exec(`INSERT INTO surface_home_widgets (id, root) VALUES ('old', '{"type":"divider"}')`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if v, err := getCurrentVersion(db); err != nil || v < 21 {
		t.Fatalf("version = %d, %v", v, err)
	}
	cols := topicsColumns(t, db, "surface_home_widgets")
	if !cols["principal"] || !cols["shared"] {
		t.Fatalf("columns: %v", cols)
	}
	var p string
	var shared int
	if err := db.QueryRow(`SELECT principal, shared FROM surface_home_widgets WHERE id = 'old'`).Scan(&p, &shared); err != nil || p != "owner" || shared != 0 {
		t.Fatalf("existing row = %q %d %v", p, shared, err)
	}
	// A row written without the column (the pre-phase-4 INSERT) is the owner's.
	if _, err := db.Exec(`INSERT INTO surface_home_widgets (id, root) VALUES ('new', 'null')`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT principal FROM surface_home_widgets WHERE id = 'new'`).Scan(&p); err != nil || p != "owner" {
		t.Fatalf("default principal = %q %v", p, err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version >= 21`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("replay: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM surface_home_widgets`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows after replay: %d %v", n, err)
	}

	ctx := context.Background()
	const ownerPic, shared1, anaOnly, bytesBefore = "aaaa", "bbbb", "cccc", "dddd"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(RecordMediaOwner(ctx, db, ownerPic, "owner", false))
	must(RecordMediaOwner(ctx, db, shared1, "m_ana", false))
	must(RecordMediaOwner(ctx, db, shared1, "m_bo", true))
	must(RecordMediaOwner(ctx, db, anaOnly, "m_ana", false))
	// Bytes stored before (no row): the owner is recorded too.
	must(RecordMediaOwner(ctx, db, bytesBefore, "m_ana", true))
	for _, c := range []struct {
		id, p string
		want  bool
	}{{ownerPic, "m_ana", false}, {shared1, "m_ana", true}, {shared1, "m_bo", true}, {anaOnly, "m_bo", false}, {bytesBefore, "owner", true}} {
		if got, err := MediaOwnedBy(ctx, db, c.id, c.p); err != nil || got != c.want {
			t.Errorf("MediaOwnedBy(%s, %s) = %v %v", c.id, c.p, got, err)
		}
	}
	only, err := MediaOnlyOwnedBy(ctx, db, "m_ana")
	must(err)
	if len(only) != 1 || only[0] != anaOnly {
		t.Fatalf("only owned by ana = %v", only)
	}
	// A file nobody recorded (stored before members, or an owner record
	// that failed) is never a purge candidate; neither is one with an
	// owner row, nor one another member also stored.
	for _, id := range only {
		if id == ownerPic || id == shared1 || id == bytesBefore || id == "unrecorded" {
			t.Fatalf("%s listed for deletion", id)
		}
	}
	// Still shown on someone else's saved surface: not deleted.
	must2 := func(q string, args ...interface{}) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	must2(`INSERT INTO surface_sessions (session_key, snapshot) VALUES ('s_owner', ?)`, `{"media":"`+anaOnly+`"}`)
	if only, _ = MediaOnlyOwnedBy(ctx, db, "m_ana"); len(only) != 0 {
		t.Fatalf("referenced media listed for deletion: %v", only)
	}
	must2(`INSERT INTO surface_home_widgets (id, principal, root) VALUES ('m_ana:todo', 'm_ana', '{}')`)
	for _, who := range []string{"m_ana", "m_bob"} {
		must2(`INSERT INTO push_devices (id, principal, auth_token_id, device_id, platform, topic, environment, token, client, device_name, app_version, created_at, updated_at)
			VALUES (?1, ?1, '', 'install-1', 'ios', 't', 'sandbox', ?1, '', '', '', '', '')`, who)
	}
	tiles, media, err := PurgePrincipalHome(ctx, db, "m_ana")
	must(err)
	var phones string
	if err := db.QueryRow(`SELECT group_concat(principal) FROM push_devices`).Scan(&phones); err != nil || phones != "m_bob" {
		t.Fatalf("phones after purge: %q %v", phones, err)
	}
	must(ForgetPrincipalDevices(ctx, db, "m_bob"))
	if err := db.QueryRow(`SELECT COUNT(*) FROM push_devices`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d phones left, %v", n, err)
	}
	if tiles != 1 || media != 3 {
		t.Fatalf("purged %d tiles, %d media rows", tiles, media)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM surface_home_widgets WHERE principal = 'owner'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("owner rows after purge: %d", n)
	}
	for _, bad := range []string{"owner", "system", ""} {
		if _, _, err := PurgePrincipalHome(ctx, db, bad); err == nil {
			t.Errorf("purged %q", bad)
		}
	}
	ids, err := MediaOwnerIDs(ctx, db)
	must(err)
	must(DeleteMediaOwnerRows(ctx, db, ids))
	if ids, _ = MediaOwnerIDs(ctx, db); len(ids) != 0 {
		t.Fatalf("rows left: %v", ids)
	}
}
