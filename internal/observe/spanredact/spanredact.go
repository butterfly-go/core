// Package spanredact keeps business values out of exported spans.
//
// Redis, GORM and database/sql instrumentation record the raw command or
// query text, and copy driver and server error messages into exception events
// and span status descriptions. Those messages routinely echo user data (a key,
// a bound value, a duplicate-entry value). Logging redaction does not reach
// span data, so the store packages hand their instrumentation a tracer
// provider wrapped by [Provider].
//
// The wrapper only changes what the span records. The error a caller receives
// from the client is never touched.
package spanredact

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Attribute keys that carry statement text or bound values, across the
// semantic convention versions the instrumentation libraries use.
const (
	keyDBStatement = "db.statement"
	keyDBQueryText = "db.query.text"

	prefixQueryParameter     = "db.query.parameter."
	prefixOperationParameter = "db.operation.parameter."

	keyExceptionType    = "exception.type"
	keyExceptionMessage = "exception.message"
	exceptionEventName  = "exception"
)

// Provider returns a tracer provider whose spans omit statement text and
// bound values and replace error messages with a type/code summary. A nil tp
// means the global provider, resolved each time a tracer is requested so the
// wrapper can be created before tracing is initialized.
func Provider(tp trace.TracerProvider) trace.TracerProvider {
	return &provider{tp: tp}
}

type provider struct {
	trace.TracerProvider // satisfies the embedded marker interface
	tp                   trace.TracerProvider
}

func (p *provider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	tp := p.tp
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	return &tracer{Tracer: tp.Tracer(name, opts...)}
}

type tracer struct {
	trace.Tracer
}

func (t *tracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	cfg := trace.NewSpanStartConfig(opts...)
	safe := []trace.SpanStartOption{
		trace.WithAttributes(filterAttributes(cfg.Attributes())...),
		trace.WithSpanKind(cfg.SpanKind()),
		trace.WithLinks(cfg.Links()...),
	}
	if cfg.NewRoot() {
		safe = append(safe, trace.WithNewRoot())
	}
	if ts := cfg.Timestamp(); !ts.IsZero() {
		safe = append(safe, trace.WithTimestamp(ts))
	}
	ctx, span := t.Tracer.Start(ctx, name, safe...)
	wrapped := &redactingSpan{Span: span}
	// Instrumentation such as the GORM plugin fetches the span back from the
	// context, so the context must carry the wrapper, not the raw span.
	return trace.ContextWithSpan(ctx, wrapped), wrapped
}

type redactingSpan struct {
	trace.Span

	mu sync.Mutex
	// summary is the safe description of the last recorded error. Libraries
	// call RecordError and then SetStatus with the raw message, so it stands in
	// for that message.
	summary string
}

func (s *redactingSpan) SetAttributes(kv ...attribute.KeyValue) {
	s.Span.SetAttributes(filterAttributes(kv)...)
}

func (s *redactingSpan) AddEvent(name string, opts ...trace.EventOption) {
	cfg := trace.NewEventConfig(opts...)
	safe := []trace.EventOption{trace.WithAttributes(filterAttributes(cfg.Attributes())...)}
	if ts := cfg.Timestamp(); !ts.IsZero() {
		safe = append(safe, trace.WithTimestamp(ts))
	}
	s.Span.AddEvent(name, safe...)
}

func (s *redactingSpan) RecordError(err error, opts ...trace.EventOption) {
	if err == nil {
		return
	}
	summary := Describe(err)
	s.mu.Lock()
	s.summary = summary
	s.mu.Unlock()

	cfg := trace.NewEventConfig(opts...)
	ts := cfg.Timestamp()
	if ts.IsZero() {
		ts = time.Now()
	}
	s.Span.AddEvent(exceptionEventName,
		trace.WithTimestamp(ts),
		trace.WithAttributes(
			attribute.String(keyExceptionType, fmt.Sprintf("%T", err)),
			attribute.String(keyExceptionMessage, summary),
		),
	)
}

func (s *redactingSpan) SetStatus(code codes.Code, _ string) {
	if code != codes.Error {
		s.Span.SetStatus(code, "")
		return
	}
	s.mu.Lock()
	summary := s.summary
	s.mu.Unlock()
	s.Span.SetStatus(codes.Error, summary)
}

func filterAttributes(in []attribute.KeyValue) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(in))
	for _, kv := range in {
		if sensitiveKey(string(kv.Key)) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func sensitiveKey(k string) bool {
	return k == keyDBStatement || k == keyDBQueryText ||
		strings.HasPrefix(k, prefixQueryParameter) ||
		strings.HasPrefix(k, prefixOperationParameter)
}

// knownErrors are errors whose own text is fixed and safe. They are matched
// with errors.Is, and the sentinel's text is used instead of the wrapper's,
// which may have added context.
var knownErrors = []error{
	context.Canceled,
	context.DeadlineExceeded,
	io.EOF,
	io.ErrUnexpectedEOF,
	sql.ErrConnDone,
	sql.ErrTxDone,
	driver.ErrBadConn,
	redis.ErrClosed,
	redis.ErrPoolExhausted,
	redis.ErrPoolTimeout,
}

// redisErrorCodes are the error prefixes a Redis server sends. Only these are
// kept: the rest of a server error often echoes a key, argument or script
// message.
var redisErrorCodes = map[string]bool{
	"ERR": true, "WRONGTYPE": true, "MOVED": true, "ASK": true, "CLUSTERDOWN": true,
	"LOADING": true, "READONLY": true, "NOAUTH": true, "NOPERM": true, "WRONGPASS": true,
	"BUSY": true, "BUSYKEY": true, "NOSCRIPT": true, "OOM": true, "EXECABORT": true,
	"MASTERDOWN": true, "TRYAGAIN": true, "CROSSSLOT": true, "NOREPLICAS": true,
	"NOTBUSY": true, "UNBLOCKED": true, "NOGROUP": true, "NOPROTO": true, "MISCONF": true,
}

// Describe summarizes err for a span without including its message: a fixed
// text for well-known errors, the error code for Redis, PostgreSQL and MySQL
// server errors, and the Go type otherwise.
func Describe(err error) string {
	for _, known := range knownErrors {
		if errors.Is(err, known) {
			return known.Error()
		}
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return "postgres error: SQLSTATE " + pgErr.Code
	}

	var myErr *mysqldriver.MySQLError
	if errors.As(err, &myErr) {
		return fmt.Sprintf("mysql error: %d (%s)", myErr.Number, string(myErr.SQLState[:]))
	}

	var redisErr interface {
		error
		RedisError()
	}
	if errors.As(err, &redisErr) {
		code, _, _ := strings.Cut(redisErr.Error(), " ")
		if redisErrorCodes[code] {
			return "redis error: " + code
		}
		return "redis error"
	}

	return fmt.Sprintf("%T (message omitted)", err)
}
