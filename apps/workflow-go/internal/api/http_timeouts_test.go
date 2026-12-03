package api

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dataflow-poc/workflow-go/internal/config"
	"github.com/prometheus/client_golang/prometheus"
)

func TestWriteTimeoutForGivesLongRoutesTheirTime(t *testing.T) {
	t.Setenv("OLLAMA_TIMEOUT_SECONDS", "480")
	s := &Server{Config: config.Config{HTTPWriteTimeout: 2 * time.Minute}}
	for path, want := range map[string]time.Duration{
		"/api/pipelines":            2 * time.Minute,
		"/api/ai/generate":          17 * time.Minute, // 2 x 480s + 60s, as nginx allows
		"/api/ai/refine":            17 * time.Minute,
		"/api/edition/audit-export": auditExportWriteTimeout,
		"/api/aiish":                2 * time.Minute,
	} {
		if got := s.writeTimeoutFor(httptest.NewRequest(http.MethodGet, path, nil)); got != want {
			t.Errorf("%s: write timeout %s, want %s", path, got, want)
		}
	}
	s.Config.HTTPWriteTimeout = 0
	if got := s.writeTimeoutFor(httptest.NewRequest(http.MethodGet, "/api/ai/generate", nil)); got != 0 {
		t.Errorf("API_WRITE_TIMEOUT_SECONDS=0 must disable write deadlines, got %s", got)
	}
}

func TestHTTPServerSetsReadAndIdleTimeouts(t *testing.T) {
	t.Setenv("API_READ_TIMEOUT_SECONDS", "")
	t.Setenv("API_IDLE_TIMEOUT_SECONDS", "")
	cfg := config.Load()
	if cfg.HTTPReadTimeout != time.Minute || cfg.HTTPIdleTimeout != 2*time.Minute || cfg.HTTPWriteTimeout != 2*time.Minute {
		t.Fatalf("defaults read=%s idle=%s write=%s; want 60s, 120s, 120s", cfg.HTTPReadTimeout, cfg.HTTPIdleTimeout, cfg.HTTPWriteTimeout)
	}
	s := &Server{Config: cfg, Registry: prometheus.NewRegistry(),
		Requests:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "r"}, []string{"method", "status"}),
		Durations: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "d"}, []string{"method"})}
	server := s.HTTPServer(":0")
	if server.ReadTimeout != time.Minute || server.IdleTimeout != 2*time.Minute || server.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("server timeouts read=%s idle=%s header=%s", server.ReadTimeout, server.IdleTimeout, server.ReadHeaderTimeout)
	}
	if server.WriteTimeout != 0 {
		t.Fatalf("server-wide WriteTimeout %s would cut AI planning short; deadlines are per request", server.WriteTimeout)
	}
}

// startTimeoutServer serves handler behind writeDeadlines on a real listener.
func startTimeoutServer(t *testing.T, cfg config.Config, handler http.Handler) string {
	t.Helper()
	s := &Server{Config: cfg}
	server := httptest.NewUnstartedServer(s.writeDeadlines(handler))
	server.Config.ReadTimeout = cfg.HTTPReadTimeout
	server.Config.IdleTimeout = cfg.HTTPIdleTimeout
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

func TestSlowResponseIsCutAtTheWriteDeadlineExceptForAI(t *testing.T) {
	t.Setenv("OLLAMA_TIMEOUT_SECONDS", "30")
	slow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = io.WriteString(w, "done")
	})
	url := startTimeoutServer(t, config.Config{HTTPWriteTimeout: 100 * time.Millisecond}, slow)
	client := &http.Client{Timeout: 5 * time.Second}
	if res, err := client.Get(url + "/api/pipelines"); err == nil {
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		t.Fatalf("a response past the write deadline arrived: %d %q", res.StatusCode, body)
	}
	res, err := client.Get(url + "/api/ai/generate")
	if err != nil {
		t.Fatalf("AI route cut by the default write deadline: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "done" {
		t.Fatalf("AI route body %q", body)
	}
}

// A client that sends headers and then trickles the body is cut off at the
// read timeout instead of holding a goroutine indefinitely.
func TestTrickledRequestBodyIsCutAtTheReadTimeout(t *testing.T) {
	readErr := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		readErr <- err
	})
	url := startTimeoutServer(t, config.Config{HTTPReadTimeout: 300 * time.Millisecond, HTTPWriteTimeout: time.Minute}, handler)
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	writer := bufio.NewWriter(conn)
	fmt.Fprintf(writer, "POST /api/pipelines HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{")
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	stop := time.After(3 * time.Second)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-readErr:
			if err == nil {
				t.Fatal("the trickled body was read in full; want the read timeout to cut it")
			}
			return
		case <-tick.C:
			_, _ = conn.Write([]byte(" ")) // one byte at a time, never finishing
		case <-stop:
			t.Fatal("the server was still reading a trickled body after 3s with a 300ms read timeout")
		}
	}
}
