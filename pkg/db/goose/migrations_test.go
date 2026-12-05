package goosemigrations

import (
	"context"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

var migrationFileName = regexp.MustCompile(`^(\d{5})_[a-z0-9_]+\.sql$`)

func TestMigrationFiles(t *testing.T) {
	entries, err := fs.ReadDir(FS, ".")
	if err != nil {
		t.Fatal(err)
	}

	var versions []int64
	for _, entry := range entries {
		name := entry.Name()
		match := migrationFileName.FindStringSubmatch(name)
		if match == nil {
			t.Errorf("%s: name must be NNNNN_snake_case.sql", name)
			continue
		}
		version, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		versions = append(versions, version)

		body, err := fs.ReadFile(FS, name)
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		if !strings.Contains(text, "-- +goose Up") {
			t.Errorf("%s: missing -- +goose Up", name)
		}
		if version > BaselineVersion && !hasDownStatements(text) {
			t.Errorf("%s: every migration after the baseline needs a -- +goose Down with statements", name)
		}
	}

	if len(versions) == 0 {
		t.Fatal("no goose migrations are embedded")
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
	for i, version := range versions {
		if version != int64(i)+BaselineVersion {
			t.Fatalf("versions must be unique and contiguous from %d; got %v", BaselineVersion, versions)
		}
	}
}

// hasDownStatements reports whether the -- +goose Down section contains at least one SQL line.
func hasDownStatements(text string) bool {
	_, down, found := strings.Cut(text, "-- +goose Down")
	if !found {
		return false
	}
	for _, line := range strings.Split(down, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "--") {
			return true
		}
	}
	return false
}

func TestBillCounterDownIsNonDestructive(t *testing.T) {
	body, err := fs.ReadFile(FS, "00008_bill_number_counter.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, down, found := strings.Cut(string(body), "-- +goose Down")
	if !found {
		t.Fatal("00008_bill_number_counter.sql has no Down section")
	}
	down = strings.ToLower(down)
	for _, destructive := range []string{
		"delete from branch_sequence",
		"truncate branch_sequence",
		"drop table branch_sequence",
	} {
		if strings.Contains(down, destructive) {
			t.Fatalf("00008 Down contains destructive operation %q", destructive)
		}
	}
}

func TestBillCounterMigrationIsFreshSystemOnly(t *testing.T) {
	body, err := fs.ReadFile(FS, "00008_bill_number_counter.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, found := strings.Cut(string(body), "-- +goose Down")
	if !found {
		t.Fatal("00008_bill_number_counter.sql has no Down section")
	}
	up = strings.ToLower(up)
	if !strings.Contains(up, "select 1") {
		t.Fatal("00008 Up must remain a no-op on fresh systems")
	}
	for _, legacy := range []string{"insert into branch_sequence", "from bill", "sequence_number"} {
		if strings.Contains(up, legacy) {
			t.Fatalf("00008 Up must not assume legacy bill data through %q", legacy)
		}
	}
}

func TestEGSReservationMigrationNamesDaemonOwner(t *testing.T) {
	body, err := fs.ReadFile(FS, "00005_egs_chain_reservation.sql")
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, "pkg/egschain") {
		t.Fatal("00005 still names the removed pkg/egschain package as the reservation owner")
	}
	if !strings.Contains(text, "queue.SQLChain") {
		t.Fatal("00005 must identify queue.SQLChain as the reservation owner")
	}
}

func TestOutboxTraceContextMigrationAppendsColumns(t *testing.T) {
	body, err := fs.ReadFile(FS, "00013_outbox_trace_context.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, found := strings.Cut(string(body), "-- +goose Down")
	if !found {
		t.Fatal("00013 missing -- +goose Down")
	}
	upLower := strings.ToLower(up)
	if strings.Contains(upLower, " after ") {
		t.Fatal("00013 must append columns without AFTER so sqlc SELECT * order matches MySQL")
	}
	for _, col := range []string{"traceparent", "request_id", "actor_user_id"} {
		if !strings.Contains(upLower, col) || !strings.Contains(strings.ToLower(down), col) {
			t.Errorf("00013 Up/Down must both reference %q", col)
		}
	}
}

func TestAuditLogsMigrationDefinesRequiredSchemaAndIndexes(t *testing.T) {
	body, err := fs.ReadFile(FS, "00014_audit_logs.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, found := strings.Cut(string(body), "-- +goose Down")
	if !found {
		t.Fatal("00014 missing -- +goose Down")
	}
	upLower := strings.ToLower(up)
	for _, token := range []string{
		"create table if not exists audit_logs",
		"occurred_at timestamp(6)",
		"actor_user_id",
		"old_values json",
		"new_values json",
		"changed_fields json",
		"trace_id char(32)",
		"idx_audit_entity_time",
		"idx_audit_actor_time",
		"idx_audit_time",
		"idx_audit_trace",
	} {
		if !strings.Contains(upLower, token) {
			t.Errorf("00014 Up missing %q", token)
		}
	}
	if !strings.Contains(strings.ToLower(down), "drop table if exists audit_logs") {
		t.Fatal("00014 Down must drop audit_logs")
	}
}

func TestERPActorAuditColumnsMigration(t *testing.T) {
	body, err := fs.ReadFile(FS, "00015_erp_actor_audit_columns.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, found := strings.Cut(string(body), "-- +goose Down")
	if !found {
		t.Fatal("00015 missing -- +goose Down")
	}
	upLower := strings.ToLower(up)
	downLower := strings.ToLower(down)

	// Strip SQL comment lines before checking DDL clauses.
	var upSQLLines []string
	for _, line := range strings.Split(upLower, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
			upSQLLines = append(upSQLLines, trimmed)
		}
	}
	upSQL := strings.Join(upSQLLines, "\n")

	if strings.Contains(upSQL, " after ") {
		t.Fatal("00015 Up must append columns without AFTER so sqlc SELECT * order matches MySQL")
	}
	if strings.Contains(upSQL, "if not exists") {
		t.Fatal("00015 Up must not use ADD COLUMN IF NOT EXISTS (unsupported in MySQL 8.0)")
	}

	expected := map[string][]string{
		"bill":                {"created_by", "updated_by", "created_at", "updated_at"},
		"credit_note":         {"created_by", "updated_by"},
		"purchase_bill":       {"created_by", "updated_by", "created_at", "updated_at"},
		"cash_voucher":        {"updated_by"},
		"product":             {"created_by", "updated_by", "created_at", "updated_at"},
		"client":              {"created_by", "updated_by"},
		"supplier":            {"created_by", "updated_by"},
		"store":               {"created_by", "updated_by"},
		"branches":            {"created_by", "updated_by"},
		"branch_zatca_config": {"created_by", "updated_by", "created_at", "updated_at"},
		"company":             {"updated_by", "updated_at"},
		"orders":              {"updated_by"},
		"user":                {"created_by", "updated_by"},
	}

	extractAlterBlock := func(sqlText, table string) string {
		re := regexp.MustCompile(`(?is)alter\s+table\s+` + regexp.QuoteMeta(table) + `\b[^;]*;`)
		return re.FindString(sqlText)
	}

	for table, cols := range expected {
		upBlock := extractAlterBlock(upLower, table)
		if upBlock == "" {
			t.Errorf("00015 Up missing ALTER TABLE %s", table)
			continue
		}
		downBlock := extractAlterBlock(downLower, table)
		if downBlock == "" {
			t.Errorf("00015 Down missing ALTER TABLE %s", table)
			continue
		}
		for _, col := range cols {
			if !strings.Contains(upBlock, "add column "+col) {
				t.Errorf("00015 Up ALTER TABLE %s missing ADD COLUMN %s", table, col)
			}
			if !strings.Contains(downBlock, "drop column "+col) {
				t.Errorf("00015 Down ALTER TABLE %s missing DROP COLUMN %s", table, col)
			}
		}
	}
}

func TestERPActorAuditColumnsContract(t *testing.T) {
	dsn := os.Getenv("GOOSE_PARITY_DSN")
	if dsn == "" {
		t.Skip("GOOSE_PARITY_DSN is not set")
	}

	ctx := context.Background()
	db, provider := openFreshGooseDB(t, dsn, "goose_erp_actor_audit")
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("goose up: %v", err)
	}

	expected := map[string][]string{
		"bill":                {"created_by", "updated_by", "created_at", "updated_at"},
		"credit_note":         {"created_by", "updated_by"},
		"purchase_bill":       {"created_by", "updated_by", "created_at", "updated_at"},
		"cash_voucher":        {"created_by", "updated_by", "created_at", "updated_at"},
		"product":             {"created_by", "updated_by", "created_at", "updated_at"},
		"client":              {"created_by", "updated_by", "created_at", "updated_at"},
		"supplier":            {"created_by", "updated_by", "created_at", "updated_at"},
		"store":               {"created_by", "updated_by", "created_at", "updated_at"},
		"branches":            {"created_by", "updated_by", "created_at", "updated_at"},
		"branch_zatca_config": {"created_by", "updated_by", "created_at", "updated_at"},
		"company":             {"updated_by", "updated_at"},
		"orders":              {"created_by", "updated_by", "created_at", "updated_at"},
		"user":                {"created_by", "updated_by", "created_at", "updated_at"},
	}

	for table, cols := range expected {
		for _, col := range cols {
			var count int
			err := db.QueryRowContext(ctx, `
				SELECT COUNT(*)
				FROM information_schema.COLUMNS
				WHERE TABLE_SCHEMA = DATABASE()
				  AND TABLE_NAME = ?
				  AND COLUMN_NAME = ?
			`, table, col).Scan(&count)
			if err != nil {
				t.Fatalf("query column %s.%s: %v", table, col, err)
			}
			if count != 1 {
				t.Errorf("expected column %s.%s to exist after goose up", table, col)
			}
		}
	}
}
