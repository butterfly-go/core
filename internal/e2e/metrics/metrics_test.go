// Package metrics_test is a /metrics regression test that runs the whole app.
//
// It lives in its own package, and so its own test binary, because
// app.RunContext registers process-wide state (the metrics registry and the
// global meter provider) and must run once per process.
package metrics_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"butterfly.orx.me/core/app"
	"butterfly.orx.me/core/store/gorm"
)

const service = "metric-audit"

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// sample is one parsed /metrics series.
type sample struct {
	name   string
	labels map[string]string
}

func scrape(t *testing.T, url string) []sample {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d", url, resp.StatusCode)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		t.Fatalf("parse /metrics: %v", err)
	}
	var out []sample
	for name, mf := range families {
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			out = append(out, sample{name: name, labels: labels})
		}
	}
	return out
}

func find(samples []sample, prefix string, match func(map[string]string) bool) []sample {
	var out []sample
	for _, s := range samples {
		if strings.HasPrefix(s.name, prefix) && match(s.labels) {
			out = append(out, s)
		}
	}
	return out
}

func matchAll(map[string]string) bool { return true }

func registerGRPC(s *grpc.Server) {
	desc := &grpc.ServiceDesc{
		ServiceName: "audit.Svc",
		HandlerType: (*interface{})(nil),
		Methods: []grpc.MethodDesc{
			{MethodName: "Echo", Handler: unary(nil)},
			{MethodName: "Fail", Handler: unary(status.Error(codes.Internal, "boom"))},
		},
	}
	s.RegisterService(desc, struct{}{})
}

func unary(fail error) func(any, context.Context, func(any) error, grpc.UnaryServerInterceptor) (any, error) {
	return func(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
		if err := dec(new(wrapperspb.StringValue)); err != nil {
			return nil, err
		}
		call := func(context.Context, any) (any, error) {
			if fail != nil {
				return nil, fail
			}
			return wrapperspb.String("ok"), nil
		}
		if interceptor == nil {
			return call(ctx, nil)
		}
		method := "Echo"
		if fail != nil {
			method = "Fail"
		}
		return interceptor(ctx, nil, &grpc.UnaryServerInfo{Server: srv, FullMethod: "/audit.Svc/" + method}, call)
	}
}

// startApp runs the app against a temp config with two named SQL pools and
// returns its listen addresses. The app is stopped when the test ends.
func startApp(t *testing.T) (httpAddr, grpcAddr, adminAddr string) {
	t.Helper()
	httpAddr, grpcAddr, adminAddr = freeAddr(t), freeAddr(t), freeAddr(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "core.yaml")
	cfg := fmt.Sprintf(`log:
  level: error
server:
  http:
    addr: %q
  grpc:
    addr: %q
  admin:
    addr: %q
store:
  db:
    primary:
      driver: mysql
      host: 127.0.0.1
      port: 1
      user: app
      password: s3cret-never-a-label
      db_name: orders
    replica:
      driver: mysql
      host: 127.0.0.1
      port: 1
      user: app
      password: s3cret-never-a-label
      db_name: orders
`, httpAddr, grpcAddr, adminAddr)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BUTTERFLY_CONFIG_TYPE", "file")
	t.Setenv("BUTTERFLY_CONFIG_FILE_PATH", cfgPath)
	// Tracing off: the service name and the pool metrics must not depend on it.
	t.Setenv("BUTTERFLY_TRACING_DISABLE", "true")
	// An environment service name must not override app.Config.Service.
	t.Setenv("OTEL_SERVICE_NAME", "from-env")

	a := app.New(&app.Config{
		Service:         service,
		ShutdownTimeout: 5 * time.Second,
		Router: func(r *gin.Engine) {
			r.GET("/ok", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
			r.GET("/boom", func(c *gin.Context) { c.String(http.StatusInternalServerError, "boom") })
		},
		GRPCRegister: registerGRPC,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.RunContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("RunContext: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("app did not shut down")
		}
	})

	waitForHTTP(t, httpAddr, done)
	return httpAddr, grpcAddr, adminAddr
}

func waitForHTTP(t *testing.T, httpAddr string, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("app stopped early: %v", err)
		default:
		}
		resp, err := http.Get("http://" + httpAddr + "/ok")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("http server did not start: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	httpAddr, grpcAddr, adminAddr := startApp(t)
	if resp, err := http.Get("http://" + httpAddr + "/boom"); err != nil {
		t.Fatal(err)
	} else {
		_ = resp.Body.Close()
	}
	conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for _, m := range []string{"Echo", "Fail"} {
		_ = conn.Invoke(context.Background(), "/audit.Svc/"+m, wrapperspb.String("x"), new(wrapperspb.StringValue))
	}

	samples := scrape(t, "http://"+adminAddr+"/metrics")

	t.Run("service name comes from app.Config.Service", func(t *testing.T) {
		info := find(samples, "target_info", matchAll)
		if len(info) != 1 {
			t.Fatalf("target_info series = %d, want 1: %v", len(info), info)
		}
		if got := info[0].labels["service_name"]; got != service {
			t.Fatalf("target_info service_name = %q, want %q", got, service)
		}
	})

	t.Run("sql pools are told apart by pool_name", func(t *testing.T) {
		for _, metric := range []string{
			"db_sql_connection_max_open",
			"db_sql_connection_open",
		} {
			pools := map[string]int{}
			for _, s := range find(samples, metric, matchAll) {
				name, ok := s.labels["pool_name"]
				if !ok {
					t.Errorf("%s series without pool_name: %v", s.name, s.labels)
				}
				pools[name]++
			}
			for _, want := range []string{"primary", "replica"} {
				if pools[want] == 0 {
					t.Errorf("%s: no series for pool_name=%q (got %v)", metric, want, pools)
				}
			}
		}
		// A GORM handle shares each pool and must not register it a second
		// time: exactly one max-open series per configured pool.
		if gorm.GetDB("primary") == nil || gorm.GetDB("replica") == nil {
			t.Fatal("expected GORM handles for both pools")
		}
		maxOpen := find(samples, "db_sql_connection_max_open", matchAll)
		if len(maxOpen) != 2 {
			t.Errorf("db_sql_connection_max_open series = %d, want 2 (one per pool): %v", len(maxOpen), maxOpen)
		}
	})

	t.Run("pool metrics never carry credentials or connection details", func(t *testing.T) {
		for _, s := range find(samples, "db_sql_connection", matchAll) {
			for k, v := range s.labels {
				if strings.Contains(v, "s3cret") || strings.Contains(v, "127.0.0.1") || strings.Contains(k, "dsn") {
					t.Errorf("%s has sensitive label %s=%q", s.name, k, v)
				}
			}
		}
	})

	t.Run("HTTP RED metrics keep status and route", func(t *testing.T) {
		got := find(samples, "http_server_request_duration", func(l map[string]string) bool {
			return l["http_route"] == "/boom" && l["http_response_status_code"] == "500"
		})
		if len(got) == 0 {
			t.Fatal("no http_server_request_duration series for /boom with status 500")
		}
	})

	t.Run("gRPC RED metrics keep method and status", func(t *testing.T) {
		got := find(samples, "rpc_server_call_duration", func(l map[string]string) bool {
			return l["rpc_method"] == "audit.Svc/Fail" && l["rpc_response_status_code"] == "INTERNAL"
		})
		if len(got) == 0 {
			t.Fatal("no rpc_server series for audit.Svc/Fail with INTERNAL")
		}
	})
}
