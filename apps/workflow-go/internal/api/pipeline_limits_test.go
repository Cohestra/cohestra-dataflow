package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dataflow-poc/workflow-go/internal/config"
	"github.com/dataflow-poc/workflow-go/internal/model"
)

func smallPipelineLimits() config.Config {
	return config.Config{MaxPipelineNodes: 3, MaxPipelineEdges: 3, MaxPipelineFanout: 2, MaxPipelineConfigBytes: 64, MaxPipelineMaxParallel: 4, MaxPipelineNodePageSize: 100}
}

func chainPipeline(nodes int) model.PipelineDefinition {
	def := model.PipelineDefinition{}
	for i := 0; i < nodes; i++ {
		def.Nodes = append(def.Nodes, model.Node{ID: fmt.Sprintf("n%d", i), Type: "transform.map"})
		if i > 0 {
			def.Edges = append(def.Edges, model.Edge{ID: fmt.Sprintf("e%d", i), Source: fmt.Sprintf("n%d", i-1), Target: fmt.Sprintf("n%d", i)})
		}
	}
	return def
}

// Every limit accepts a definition exactly at the limit and rejects one over.
func TestPipelineLimitsAcceptTheLimitAndRejectOneOver(t *testing.T) {
	cfg := smallPipelineLimits()
	fanout := func(targets int) model.PipelineDefinition {
		def := model.PipelineDefinition{Nodes: []model.Node{{ID: "root", Type: "transform.map"}}}
		for i := 0; i < targets; i++ {
			id := fmt.Sprintf("t%d", i)
			def.Nodes = append(def.Nodes, model.Node{ID: id, Type: "transform.map"})
			def.Edges = append(def.Edges, model.Edge{ID: "e" + id, Source: "root", Target: id})
		}
		return def
	}
	withConfig := func(bytes int) model.PipelineDefinition {
		// {"v":"..."} is 8 bytes of JSON around the value.
		return model.PipelineDefinition{Nodes: []model.Node{{ID: "n", Type: "transform.map", Config: map[string]interface{}{"v": strings.Repeat("x", bytes-8)}}}}
	}
	withParallel := func(n int) model.PipelineDefinition {
		def := chainPipeline(1)
		def.Concurrency = &model.Concurrency{MaxParallelNodes: n}
		return def
	}
	withPageSize := func(n int) model.PipelineDefinition {
		def := chainPipeline(1)
		def.Nodes[0].Ingestion = &model.IngestionConfig{PageSize: n}
		return def
	}
	cases := []struct {
		name      string
		at, over  model.PipelineDefinition
		errSubstr string
	}{
		{"nodes", chainPipeline(3), chainPipeline(4), "4 nodes, exceeding the limit of 3"},
		{"edges", model.PipelineDefinition{Nodes: chainPipeline(3).Nodes, Edges: append(chainPipeline(3).Edges, model.Edge{ID: "x", Source: "n0", Target: "n2"})},
			model.PipelineDefinition{Nodes: chainPipeline(3).Nodes, Edges: append(chainPipeline(3).Edges, model.Edge{ID: "x", Source: "n0", Target: "n2"}, model.Edge{ID: "y", Source: "n1", Target: "n0"})}, "4 edges, exceeding the limit of 3"},
		{"fan-out", fanout(2), fanout(3), "fans out to more than 2 edges"},
		{"config bytes", withConfig(64), withConfig(65), "config is 65 bytes, exceeding the limit of 64"},
		{"maxParallelNodes", withParallel(4), withParallel(5), "maxParallelNodes 5 exceeds the limit of 4"},
		{"ingestion pageSize", withPageSize(100), withPageSize(101), "pageSize 101 exceeds the limit of 100"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cfg
			if tc.name == "fan-out" {
				// Room for the extra nodes and edges, so only fan-out trips.
				cfg.MaxPipelineNodes, cfg.MaxPipelineEdges = 10, 10
			}
			if err := validatePipelineLimits(tc.at, cfg); err != nil {
				t.Fatalf("at the limit: %v", err)
			}
			err := validatePipelineLimits(tc.over, cfg)
			if err == nil || !strings.Contains(err.Error(), tc.errSubstr) {
				t.Fatalf("one over the limit: err=%v, want %q", err, tc.errSubstr)
			}
		})
	}
}

func TestZeroPipelineLimitMeansUnlimited(t *testing.T) {
	big := chainPipeline(50)
	big.Nodes[0].Config = map[string]interface{}{"v": strings.Repeat("x", 1000)}
	big.Concurrency = &model.Concurrency{MaxParallelNodes: 1000}
	if err := validatePipelineLimits(big, config.Config{}); err != nil {
		t.Fatalf("an unset (zero) limit rejected a pipeline: %v", err)
	}
}

func TestPipelineLimitDefaultsAreSet(t *testing.T) {
	cfg := config.Load()
	for name, value := range map[string]int{
		"MAX_PIPELINE_NODES": cfg.MaxPipelineNodes, "MAX_PIPELINE_EDGES": cfg.MaxPipelineEdges, "MAX_FANOUT": cfg.MaxPipelineFanout,
		"MAX_PIPELINE_CONFIG_BYTES": cfg.MaxPipelineConfigBytes, "MAX_PIPELINE_MAX_PARALLEL": cfg.MaxPipelineMaxParallel, "MAX_PIPELINE_NODE_PAGE_SIZE": cfg.MaxPipelineNodePageSize,
	} {
		if value <= 0 {
			t.Errorf("%s defaults to %d, which leaves it unlimited", name, value)
		}
	}
}

// A version saved before the limits (or under a higher setting) cannot be
// activated, run or promoted.
func TestControlStoredPipelineOverTheLimitsIsRefused(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	oversized := chainPipeline(4)
	oversized.ID, oversized.Name, oversized.Trigger = f.pipeline, "oversized", model.Trigger{Type: "manual"}
	body, _ := json.Marshal(oversized)
	if _, err := f.db.Pool.Exec(ctx, `UPDATE pipelines SET definition=$2 WHERE id=$1`, f.pipeline, body); err != nil {
		t.Fatal(err)
	}
	cfg := config.Load()
	cfg.MaxPipelineNodes = 3
	s := &Server{DB: f.app, Config: cfg}
	owner := model.TenantContext{TenantID: f.tenant, UserID: f.user, Role: "owner", EmailVerified: true}
	mux := http.NewServeMux()
	mux.Handle("POST /api/pipelines/{rowId}/activate", handle(s.pipelineActivate))
	mux.Handle("POST /api/pipelines/{rowId}/run", handle(s.pipelineRun))
	mux.Handle("POST /api/pipelines/{rowId}/promote", handle(func(w http.ResponseWriter, r *http.Request) error { return s.pipelinePromote(w, r, false) }))
	for _, action := range []string{"activate", "run", "promote"} {
		response := httptest.NewRecorder()
		request := withTenant(httptest.NewRequest(http.MethodPost, "/api/pipelines/"+f.pipeline+"/"+action, strings.NewReader("{}")), owner)
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "exceeding the limit of 3") {
			t.Fatalf("%s: status=%d body=%s; want 400 naming the node limit", action, response.Code, response.Body.String())
		}
	}
	var status string
	if err := f.db.Pool.QueryRow(ctx, `SELECT status FROM pipelines WHERE id=$1`, f.pipeline).Scan(&status); err != nil || status == "active" {
		t.Fatalf("pipeline status = %q, %v; the refused activation must not change it", status, err)
	}
}

func TestPipelineLimitsEndpointReportsTheConfiguredLimits(t *testing.T) {
	s := &Server{Config: smallPipelineLimits()}
	mux := http.NewServeMux()
	s.registerPipelines(mux)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/pipelines/limits", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status %d: %s", response.Code, response.Body.String())
	}
	var got map[string]int
	if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"maxNodes": 3, "maxEdges": 3, "maxFanout": 2, "maxConfigBytes": 64, "maxParallelNodes": 4, "maxPageSize": 100}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %d, want %d (body %s)", key, got[key], value, response.Body.String())
		}
	}
	if len(got) != len(want) {
		t.Errorf("unexpected fields in %s", response.Body.String())
	}
}

// Triggered runs (webhook, event, retry, backfill) all start in fireExecution,
// which refuses a stored pipeline that is over the limits before any quota is
// spent or workflow started.
func TestTriggeredRunOverTheLimitsIsRefused(t *testing.T) {
	cfg := smallPipelineLimits()
	s := &Server{Config: cfg}
	_, err := s.fireExecution(context.Background(), chainPipeline(4), "row", "webhook", model.EnvironmentTest, nil, "", "", "")
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusBadRequest || !strings.Contains(httpErr.Message, "exceeding the limit of 3") {
		t.Fatalf("fireExecution over the node limit: err=%v; want a 400 naming the limit", err)
	}
}

// An event for an over-limit pipeline can never be delivered, so it is
// rejected once instead of being retried until it is dead-lettered.
func TestEventForOverLimitPipelineIsRejectedForGood(t *testing.T) {
	cfg := smallPipelineLimits()
	if err := eventAdmissionError(chainPipeline(4), cfg); err == nil || !strings.Contains(err.Error(), "exceeding the limit of 3") {
		t.Fatalf("eventAdmissionError over the node limit = %v", err)
	}
	if err := eventAdmissionError(chainPipeline(3), cfg); err != nil {
		t.Fatalf("eventAdmissionError at the limit = %v", err)
	}
}

func TestBackfillPageSizeStaysWithinTheLimit(t *testing.T) {
	for _, tc := range []struct{ pageSize, limit, want int }{
		{0, 100000, 10000}, {50000, 100000, 50000}, {200000, 100000, 100000}, {0, 5000, 5000}, {0, 0, 10000},
	} {
		if got := backfillPageSize(tc.pageSize, tc.limit); got != tc.want {
			t.Errorf("backfillPageSize(%d, %d) = %d, want %d", tc.pageSize, tc.limit, got, tc.want)
		}
	}
}
