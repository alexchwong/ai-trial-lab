package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAdvanceSafetyMetadataRevokesLegacyApprovalAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "atl.db")
	db, err := openAtSchema(path, PriorSafetySchema)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := Now()
	if _, _, err := db.DB.Exec(`INSERT INTO app(id,name,target_json,management_kind,state,created_at,updated_at)
VALUES('app','test','{}','pending','new',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.DB.Exec(`INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,installer_route_id,created_at,updated_at)
VALUES('op','app','install','applying','x','{}','old',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if err := AdvanceSafetyMetadata(path); err == nil {
		t.Fatal("advanced with an unresolved effect")
	}
	if version, err := MetadataSchema(path); err != nil || version != PriorSafetySchema {
		t.Fatalf("refusal changed schema: %d, %v", version, err)
	}
	if _, _, err := db.DB.Exec(`UPDATE operation SET state='awaiting_approval' WHERE id='op'`); err != nil {
		t.Fatal(err)
	}
	if err := AdvanceSafetyMetadata(path); err != nil {
		t.Fatal(err)
	}
	if old, err := openAtSchema(path, PriorSafetySchema); err == nil {
		old.Close()
		t.Fatal("prior schema path opened schema 4")
	}
	reopened, err := OpenExistingSafety(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	row, err := reopened.DB.QueryRow(`SELECT state FROM operation WHERE id='op'`)
	if err != nil || row.Str("state") != "cancelled" {
		t.Fatalf("legacy approval survived transition: %v, %v", row, err)
	}
}

func TestSchema3PreservesPriorJournalAndMigratesBootstrapEvidence(t *testing.T) {
	p := filepath.Join(t.TempDir(), "atl.db")
	old, err := OpenLegacy(p)
	if err != nil {
		t.Fatal(err)
	}
	now := Now()
	for _, sql := range []string{
		`INSERT INTO app(id,name,target_json,management_kind,state,created_at,updated_at) VALUES('app','test','{}','pending','new',?,?)`,
		`INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,created_at,updated_at) VALUES('op','app','install','failed','x','{}',?,?)`,
	} {
		if _, _, err := old.DB.Exec(sql, now, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := old.DB.Exec(`INSERT INTO lifecycle_effect VALUES('op',1,'container','target','exact','remove','intent',NULL,?)`, now); err != nil {
		t.Fatal(err)
	}
	// An unreadable legacy value is still evidence and must not be discarded.
	const attempt = `{"id":`
	if err := old.SetSetting("bootstrap.attempt", attempt, 0); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	current, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	row, err := current.DB.QueryRow("PRAGMA user_version")
	if err != nil || row.Int("user_version") != int64(SchemaVersion) {
		t.Fatalf("schema = %v, %v", row, err)
	}
	row, err = current.DB.QueryRow("SELECT * FROM lifecycle_effect WHERE operation_id='op' AND seq=1")
	if err != nil || row.Str("identity") != "exact" || row.Str("state") != "intent" || row["owned_object_id"] != nil {
		t.Fatalf("historical journal changed: %v, %v", row, err)
	}
	row, err = current.DB.QueryRow("SELECT * FROM maintenance WHERE action='legacy_bootstrap'")
	var result map[string]string
	if err != nil || row.Str("state") != "interrupted" || json.Unmarshal([]byte(row.Str("result_json")), &result) != nil || result["legacy_bootstrap_attempt"] != attempt {
		t.Fatalf("legacy evidence was lost: %v, %v", row, err)
	}
	if got, _, err := current.GetSetting("bootstrap.attempt"); err != nil || got != "" {
		t.Fatalf("legacy setting still active: %q, %v", got, err)
	}

	for _, sql := range []string{
		`INSERT INTO lifecycle_effect(seq,kind,name,identity,effect,state,at) VALUES(2,'container','target','exact','remove','intent',?)`,
		`INSERT INTO lifecycle_effect(operation_id,maintenance_id,seq,kind,name,identity,effect,state,at) SELECT 'op',id,2,'container','target','exact','remove','intent',? FROM maintenance`,
		`INSERT INTO lifecycle_effect(maintenance_id,seq,kind,name,identity,effect,state,at) VALUES('missing',2,'container','target','exact','remove','intent',?)`,
	} {
		if _, _, err := current.DB.Exec(sql, now); err == nil {
			t.Fatalf("accepted an invalid journal owner: %s", sql)
		}
	}
	if _, _, err := current.DB.Exec(`INSERT INTO lifecycle_effect(maintenance_id,seq,kind,name,identity,effect,state,at)
SELECT id,1,'container','target','exact','stop','intent',? FROM maintenance`, now); err != nil {
		t.Fatal(err)
	}
	if err := current.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err := OpenLegacy(p); err == nil {
		db.Close()
		t.Fatal("test-only supervisor schema path accepted schema 3")
	}

	snapshot, err := OpenLegacy(p + ".v2.snapshot")
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	if got, _, err := snapshot.GetSetting("bootstrap.attempt"); err != nil || got != attempt {
		t.Fatalf("v2 snapshot lost original attempt: %q, %v", got, err)
	}
}

func TestSchema3SnapshotFailureLeavesV2Unchanged(t *testing.T) {
	p := filepath.Join(t.TempDir(), "atl.db")
	db, err := OpenLegacy(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting("bootstrap.attempt", "old attempt", 0); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p+".v2.snapshot", 0o700); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(p); err == nil {
		db.Close()
		t.Fatal("schema 3 opened without a snapshot")
	}
	db, err = OpenLegacy(p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	row, err := db.DB.QueryRow("PRAGMA user_version")
	if err != nil || row.Int("user_version") != 2 {
		t.Fatalf("original schema changed: %v, %v", row, err)
	}
	if got, _, err := db.GetSetting("bootstrap.attempt"); err != nil || got != "old attempt" {
		t.Fatalf("original attempt changed: %q, %v", got, err)
	}
}

func TestSchema3RefusesCorruptMetadata(t *testing.T) {
	p := filepath.Join(t.TempDir(), "atl.db")
	const original = "not a database"
	if err := os.WriteFile(p, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(p); err == nil {
		db.Close()
		t.Fatal("opened corrupt metadata as an empty database")
	}
	if got, err := os.ReadFile(p); err != nil || string(got) != original {
		t.Fatalf("corrupt metadata was replaced: %q, %v", got, err)
	}
}
