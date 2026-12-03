package store

// These tests check what Redis, database/sql and GORM spans contain after
// export. They use a fake Redis server and a fake SQL driver that echo their
// input in error messages, like the real servers do, so they need no Docker.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"butterfly.orx.me/core/internal/observe/spantest"
	"butterfly.orx.me/core/mod"
	gormstore "butterfly.orx.me/core/store/gorm"
)

const (
	marker     = spantest.Marker
	echoMarker = spantest.Marker + spantest.EchoSuffix
)

// noMarker fails when the marker, or the raw statement/parameter attributes,
// appear anywhere in the exported spans.
func noMarker(t *testing.T, exp *tracetest.InMemoryExporter) string {
	t.Helper()
	dump := spantest.Dump(exp)
	if strings.Contains(dump, marker) {
		t.Fatalf("business value leaked into spans:\n%s", dump)
	}
	for _, key := range []string{"db.statement", "db.query.text", "db.query.parameter", "db.operation.parameter"} {
		if strings.Contains(dump, key) {
			t.Fatalf("span carries %s:\n%s", key, dump)
		}
	}
	return dump
}

func wantInDump(t *testing.T, dump string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(dump, p) {
			t.Fatalf("spans do not contain %q:\n%s", p, dump)
		}
	}
}

func TestRedisSpansOmitCommandArguments(t *testing.T) {
	exp := spantest.Install(t)
	addr := spantest.StartRedis(t)
	withCoreStore(t, mod.StoreConfig{
		Redis: map[string]mod.RedisConfig{"cache": {Addr: addr, DialTimeout: 2 * time.Second}},
	})
	if err := InitRedis(); err != nil {
		t.Fatalf("InitRedis: %v", err)
	}
	client := GetRedisClient("cache")
	ctx := context.Background()

	// Single command: name, timing and server address stay; arguments go.
	if err := client.Set(ctx, "user:"+marker, marker, 0).Err(); err != nil {
		t.Fatalf("set: %v", err)
	}

	// An error that quotes the arguments. The application still gets it whole.
	err := client.Do(ctx, "BADCMD", "user:"+marker, marker).Err()
	if err == nil || !strings.Contains(err.Error(), marker) {
		t.Fatalf("the application error was altered: %v", err)
	}
	err = client.Set(ctx, "k", echoMarker, 0).Err()
	if err == nil || !strings.Contains(err.Error(), marker) {
		t.Fatalf("the application error was altered: %v", err)
	}

	// Pipeline.
	_, err = client.Pipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, "user:"+marker, marker, 0)
		p.Get(ctx, "user:"+marker)
		p.Do(ctx, "BADCMD", marker)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), marker) {
		t.Fatalf("the application error was altered: %v", err)
	}

	dump := noMarker(t, exp)
	wantInDump(t, dump,
		`span "set"`,
		`span "badcmd"`,
		`span "redis.pipeline set get badcmd"`,
		"db.system=redis",
		"db.redis.num_cmd=3",
		"server.address=127.0.0.1",
		"status=Error",
		"redis error: ERR",
		"redis error: WRONGTYPE",
		`event "exception"`,
	)
}

func TestSQLSpansOmitQueryTextAndErrorValues(t *testing.T) {
	exp := spantest.Install(t)
	spantest.RegisterDriver("spantest-sql")
	db, err := openSQL("spantest-sql", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	// A SQL literal and a bound value.
	if _, err := db.ExecContext(ctx, "INSERT INTO users (name) VALUES ('"+marker+"')"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, "SELECT id FROM users WHERE name = ?", marker)
	if err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()

	// A driver error that quotes the bound value.
	_, err = db.ExecContext(ctx, "INSERT INTO users (name) VALUES (?)", echoMarker)
	if err == nil || !strings.Contains(err.Error(), marker) {
		t.Fatalf("the application error was altered: %v", err)
	}

	dump := noMarker(t, exp)
	wantInDump(t, dump,
		`span "sql.conn.exec"`,
		`span "sql.conn.query"`,
		"status=Error",
		"mysql error: 1062 (23000)",
		`event "exception"`,
	)
}

// TestGORMOnSharedPoolSpansOmitValues covers the path real services take:
// GORM on top of the pool the SQL store opened, where the otelsql spans and
// the GORM spans are both exported.
func TestGORMOnSharedPoolSpansOmitValues(t *testing.T) {
	exp := spantest.Install(t)
	spantest.RegisterDriver("spantest-sql")
	db, err := openSQL("spantest-sql", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := gormstore.RegisterFromSQL("primary", db); err != nil {
		t.Fatal(err)
	}
	g := gormstore.GetDB("primary")

	var found []map[string]any
	if err := g.Table("users").Where("name = ?", marker).Find(&found).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Raw("SELECT id FROM users WHERE name = ? OR name = 'literal-"+marker+"'", marker).Scan(&found).Error; err != nil {
		t.Fatal(err)
	}
	err = g.Exec("INSERT INTO users (name) VALUES (?)", echoMarker).Error
	if err == nil || !strings.Contains(err.Error(), marker) {
		t.Fatalf("the application error was altered: %v", err)
	}

	dump := noMarker(t, exp)
	wantInDump(t, dump,
		"db.operation.name=select",
		"db.operation.name=insert",
		"db.collection.name=users",
		`span "sql.conn.query"`,
		"status=Error",
		"mysql error: 1062 (23000)",
	)
}
