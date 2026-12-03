// Package spantest has helpers for tests that check what exported spans
// contain: an in-memory span exporter, a fake database/sql driver and a fake
// Redis server that echo their input back in errors, the way real servers do.
package spantest

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Marker is a made-up business value. Tests put it in keys, arguments and
// SQL literals, and then assert it appears nowhere in the exported spans.
const Marker = "zz-marker-5c1f9e"

// EchoSuffix, appended to an argument, makes the fake servers fail the call
// with an error message that quotes that argument.
const EchoSuffix = "-echo"

const (
	errDupEntry = 1062 // MySQL ER_DUP_ENTRY
	crlf        = "\r\n"
)

// Install makes a recording tracer provider the global one for the duration
// of the test and returns its exporter. Instrumentation created after the
// call exports to it.
func Install(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(t.Context())
	})
	return exp
}

// Dump renders every span in full (name, attributes, events, status) as text,
// for substring assertions.
func Dump(exp *tracetest.InMemoryExporter) string {
	var b strings.Builder
	for _, s := range exp.GetSpans() {
		fmt.Fprintf(&b, "span %q kind=%s status=%s %q\n", s.Name, s.SpanKind, s.Status.Code, s.Status.Description)
		for _, kv := range s.Attributes {
			fmt.Fprintf(&b, "  attr %s=%s\n", kv.Key, kv.Value.String())
		}
		for _, ev := range s.Events {
			fmt.Fprintf(&b, "  event %q\n", ev.Name)
			for _, kv := range ev.Attributes {
				fmt.Fprintf(&b, "    attr %s=%s\n", kv.Key, kv.Value.String())
			}
		}
	}
	return b.String()
}

// ---- fake database/sql driver ----

var (
	driverMu   sync.Mutex
	driverSeen = map[string]bool{}
)

// RegisterDriver registers the fake driver under name, once. A query or exec
// whose first argument ends in [EchoSuffix] fails with a MySQL duplicate-entry
// error quoting that argument; anything else succeeds with no rows.
func RegisterDriver(name string) {
	driverMu.Lock()
	defer driverMu.Unlock()
	if driverSeen[name] {
		return
	}
	driverSeen[name] = true
	sql.Register(name, fakeDriver{})
}

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return &fakeConn{}, nil }

type fakeConn struct{}

func (*fakeConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (*fakeConn) Close() error                        { return nil }
func (*fakeConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }

func (*fakeConn) check(args []driver.NamedValue) error {
	if len(args) == 0 {
		return nil
	}
	if s, ok := args[0].Value.(string); ok && strings.HasSuffix(s, EchoSuffix) {
		return &mysqldriver.MySQLError{
			Number:   errDupEntry,
			SQLState: [5]byte{'2', '3', '0', '0', '0'},
			Message:  fmt.Sprintf("Duplicate entry '%s' for key 'users.name'", s),
		}
	}
	return nil
}

func (c *fakeConn) QueryContext(_ context.Context, _ string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.check(args); err != nil {
		return nil, err
	}
	return &emptyRows{}, nil
}

func (c *fakeConn) ExecContext(_ context.Context, _ string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.check(args); err != nil {
		return nil, err
	}
	return driver.RowsAffected(1), nil
}

type emptyRows struct{}

func (*emptyRows) Columns() []string         { return []string{"id", "name"} }
func (*emptyRows) Close() error              { return nil }
func (*emptyRows) Next([]driver.Value) error { return io.EOF }

// ---- fake Redis server ----

// StartRedis serves a minimal Redis on a loopback port and returns its
// address. It answers PING, SET, GET and CLIENT, and fails BADCMD (and any
// other unknown command) with an error that quotes the arguments the way a real
// server does: "ERR unknown command 'X', with args beginning with: 'a' 'b'".
func StartRedis(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveRedis(conn)
		}
	}()
	return ln.Addr().String()
}

func serveRedis(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	for {
		args, err := readCommand(r)
		if err != nil {
			return
		}
		if _, err := io.WriteString(conn, reply(args)); err != nil {
			return
		}
	}
}

func reply(args []string) string {
	switch strings.ToUpper(args[0]) {
	case "PING":
		return "+PONG\r\n"
	case "SET":
		if len(args) > 2 && strings.HasSuffix(args[2], EchoSuffix) {
			return "-WRONGTYPE Operation against a key holding the wrong kind of value: " + args[2] + "\r\n"
		}
		return "+OK\r\n"
	case "GET":
		return "$5\r\nvalue\r\n"
	case "CLIENT":
		if len(args) > 1 && strings.EqualFold(args[1], "SETINFO") {
			return "+OK\r\n"
		}
	}
	quoted := make([]string, 0, len(args)-1)
	for _, a := range args[1:] {
		quoted = append(quoted, "'"+a+"'")
	}
	return fmt.Sprintf("-ERR unknown command '%s', with args beginning with: %s\r\n", args[0], strings.Join(quoted, " "))
}

func readCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 || line[0] != '*' {
		return nil, fmt.Errorf("bad request %q", line)
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, n)
	for range n {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+len(crlf))
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}
