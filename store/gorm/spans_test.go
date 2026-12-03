package gorm

import (
	"database/sql"
	"strings"
	"testing"

	"gorm.io/driver/mysql"

	"butterfly.orx.me/core/internal/observe/spantest"
)

// TestNewDBSpansOmitValues covers the standalone client (NewDB), which owns
// its *sql.DB and so has no database/sql spans, only GORM's.
func TestNewDBSpansOmitValues(t *testing.T) {
	exp := spantest.Install(t)
	spantest.RegisterDriver("spantest-sql")
	sqlDB, err := sql.Open("spantest-sql", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	db, err := openDB(mysql.New(mysql.Config{Conn: sqlDB, SkipInitializeWithVersion: true}), "app:pw@tcp(127.0.0.1:3306)/shop")
	if err != nil {
		t.Fatal(err)
	}

	marker := spantest.Marker
	echo := marker + spantest.EchoSuffix

	var found []map[string]any
	if err := db.Table("users").Where("name = ?", marker).Find(&found).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE users SET note = 'literal-"+marker+"' WHERE id = ?", 7).Error; err != nil {
		t.Fatal(err)
	}
	// The error returned to the caller is the driver's, unchanged.
	err = db.Exec("INSERT INTO users (name) VALUES (?)", echo).Error
	if err == nil || !strings.Contains(err.Error(), marker) {
		t.Fatalf("the application error was altered: %v", err)
	}

	dump := spantest.Dump(exp)
	if strings.Contains(dump, marker) {
		t.Fatalf("business value leaked into spans:\n%s", dump)
	}
	for _, key := range []string{"db.query.text", "db.statement"} {
		if strings.Contains(dump, key) {
			t.Fatalf("span carries %s:\n%s", key, dump)
		}
	}
	for _, want := range []string{
		"db.operation.name=select",
		"db.operation.name=update",
		"db.operation.name=insert",
		"db.collection.name=users",
		"db.system.name=mysql",
		"status=Error",
		"mysql error: 1062 (23000)",
		`event "exception"`,
	} {
		if !strings.Contains(dump, want) {
			t.Fatalf("spans do not contain %q:\n%s", want, dump)
		}
	}
}
