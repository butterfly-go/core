package spanredact

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

const secret = "zz-secret-value"

type redisErr string

func (e redisErr) Error() string { return string(e) }
func (redisErr) RedisError()     {}

func TestDescribe(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"canceled", fmt.Errorf("op for %s: %w", secret, context.Canceled), "context canceled"},
		{"deadline", context.DeadlineExceeded, "context deadline exceeded"},
		{"postgres", &pgconn.PgError{Code: "23505", Message: "duplicate key " + secret}, "postgres error: SQLSTATE 23505"},
		{
			"mysql",
			&mysqldriver.MySQLError{Number: 1062, SQLState: [5]byte{'2', '3', '0', '0', '0'}, Message: "Duplicate entry '" + secret + "'"},
			"mysql error: 1062 (23000)",
		},
		{"redis code", redisErr("WRONGTYPE bad value " + secret), "redis error: WRONGTYPE"},
		{"redis wrapped", fmt.Errorf("pipeline: %w", redisErr("ERR unknown command '"+secret+"'")), "redis error: ERR"},
		{"redis unknown code", redisErr(strings.ToUpper(secret) + " boom"), "redis error"},
		{"redis closed", redis.ErrClosed, redis.ErrClosed.Error()},
		{"other", errors.New("dial " + secret), "*errors.errorString (message omitted)"},
	}
	for _, tt := range tests {
		got := Describe(tt.err)
		if got != tt.want {
			t.Errorf("%s: Describe = %q, want %q", tt.name, got, tt.want)
		}
		if strings.Contains(strings.ToLower(got), secret) {
			t.Errorf("%s: description leaks the value: %q", tt.name, got)
		}
	}
}

func newTracer(t *testing.T) (trace.Tracer, *tracetest.InMemoryExporter) {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return Provider(tp).Tracer("test"), exp
}

func TestSpanDropsStatementAttributesAndKeepsTheRest(t *testing.T) {
	tr, exp := newTracer(t)
	_, span := tr.Start(context.Background(), "op",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("db.statement", secret), attribute.String("db.system", "redis")))
	span.SetAttributes(
		attribute.String("db.query.text", secret),
		attribute.String("db.query.parameter.1", secret),
		attribute.String("db.operation.parameter.x", secret),
		attribute.String("db.operation.name", "select"),
	)
	span.AddEvent("e", trace.WithAttributes(attribute.String("db.query.text", secret), attribute.Int("n", 3)))
	span.End()

	spans := exp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("got %d spans", len(spans))
	}
	s := spans[0]
	if s.SpanKind != trace.SpanKindClient {
		t.Errorf("span kind = %v", s.SpanKind)
	}
	got := map[string]bool{}
	for _, kv := range s.Attributes {
		got[string(kv.Key)] = true
		if strings.Contains(kv.Value.String(), secret) {
			t.Errorf("attribute %s leaks the value", kv.Key)
		}
	}
	if !got["db.system"] || !got["db.operation.name"] || len(got) != 2 {
		t.Errorf("attributes = %v, want db.system and db.operation.name only", got)
	}
	if len(s.Events) != 1 || len(s.Events[0].Attributes) != 1 || s.Events[0].Attributes[0].Key != "n" {
		t.Errorf("events = %+v", s.Events)
	}
}

func TestSpanErrorKeepsTypeAndStatusButNotMessage(t *testing.T) {
	tr, exp := newTracer(t)
	_, span := tr.Start(context.Background(), "op")
	err := redisErr("ERR bad arg '" + secret + "'")
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	span.End()

	s := exp.GetSpans()[0]
	if s.Status.Code != codes.Error || s.Status.Description != "redis error: ERR" {
		t.Errorf("status = %+v", s.Status)
	}
	if len(s.Events) != 1 || s.Events[0].Name != "exception" {
		t.Fatalf("events = %+v", s.Events)
	}
	attrs := map[string]string{}
	for _, kv := range s.Events[0].Attributes {
		attrs[string(kv.Key)] = kv.Value.String()
	}
	if attrs["exception.type"] != "spanredact.redisErr" || attrs["exception.message"] != "redis error: ERR" {
		t.Errorf("exception attributes = %v", attrs)
	}
}

func TestStatusDescriptionWithoutRecordedErrorIsDropped(t *testing.T) {
	tr, exp := newTracer(t)
	_, span := tr.Start(context.Background(), "op")
	span.SetStatus(codes.Error, "raw "+secret)
	span.End()
	if d := exp.GetSpans()[0].Status.Description; d != "" {
		t.Errorf("description = %q", d)
	}
}

func TestContextCarriesTheWrappedSpan(t *testing.T) {
	// The GORM plugin reads the span back from the context to set attributes.
	tr, exp := newTracer(t)
	ctx, span := tr.Start(context.Background(), "op")
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("db.query.text", secret))
	_, child := tr.Start(ctx, "child")
	child.End()
	span.End()

	spans := exp.GetSpans()
	for _, s := range spans {
		for _, kv := range s.Attributes {
			if strings.Contains(kv.Value.String(), secret) {
				t.Fatalf("span %s leaks the value", s.Name)
			}
		}
	}
	if len(spans) != 2 || spans[0].Parent.SpanID() != spans[1].SpanContext.SpanID() {
		t.Fatalf("child span is not linked to its parent: %+v", spans)
	}
}
