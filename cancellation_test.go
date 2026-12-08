package redisrouter

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/prometheus/client_golang/prometheus"
)

// Hold a real TCP reply until the handler is demonstrably inside GET. The
// server must see the cancelled socket close, even with a long lookup timeout.
func TestInterruptedLookup(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		status        int
	}{
		{"disconnect", "client_cancelled", 499},
		{"deadline", "lookup_timeout", http.StatusGatewayTimeout},
		{"redis-failure", "redis_error", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			wire := make(chan error, 1)
			go func() {
				c, err := l.Accept()
				if err != nil {
					wire <- err
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				reader := bufio.NewReader(c)
				for _, expected := range []string{"*2\r\n", "$3\r\n", "GET\r\n", "$1\r\n", "k\r\n"} {
					line, err := reader.ReadString('\n')
					if err != nil || line != expected {
						wire <- errors.New("GET did not reach Redis")
						return
					}
				}
				switch tc.name {
				case "disconnect":
					cancel()
				case "redis-failure":
					_, err := io.WriteString(c, "-ERR fixture failure\r\n")
					wire <- err
					return
				}
				_, err = reader.ReadByte()
				if errors.Is(err, io.EOF) {
					err = nil
				}
				wire <- err
			}()
			limit := 30 * time.Second
			if tc.name == "deadline" {
				limit = 500 * time.Millisecond
			}
			reg := prometheus.NewRegistry()
			metrics, err := newRouterMetrics(reg)
			if err != nil {
				t.Fatal(err)
			}
			m := &RedisRouter{client: routePool(l.Addr().String(), "", 0, limit), metrics: metrics, Key: "k", Timeout: caddy.Duration(limit)}
			defer m.Cleanup()
			ctx = context.WithValue(ctx, caddy.ReplacerCtxKey, caddy.NewReplacer())
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
			err = m.ServeHTTP(httptest.NewRecorder(), r, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
				t.Fatal("lookup forwarded an unsuccessful request")
				return nil
			}))
			var he caddyhttp.HandlerError
			if !errors.As(err, &he) || he.StatusCode != tc.status {
				t.Fatalf("got %v, want %d", err, tc.status)
			}
			if err := <-wire; err != nil {
				t.Fatal(err)
			}
			if count := lookupCount(t, reg, tc.outcome); count != 1 {
				t.Fatalf("%s count=%v", tc.outcome, count)
			}
		})
	}
}
