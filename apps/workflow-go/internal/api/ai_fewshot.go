package api

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dataflow-poc/workflow-go/internal/model"
)

// Few-shot planner examples ("runtime training"). A held-out bake-off showed
// category-matched examples lift small local models more than a QLoRA adapter
// trained on a handful of rows, so the planner can prepend two worked examples
// chosen for the request's shape. Enable with AI_FEW_SHOT=true; examples use
// fictional connections that never exist in a tenant, and must stay disjoint
// from tests/ai-evals cases so evaluation remains held out.

type aiFewShotExample struct {
	Category string
	Request  string
	Output   aiFewShotOutput
}

type aiFewShotOutput struct {
	Status        aiPipelineStatus         `json:"status"`
	Reason        string                   `json:"reason"`
	SuggestedName string                   `json:"suggestedName"`
	Questions     []string                 `json:"questions"`
	Assumptions   []string                 `json:"assumptions"`
	Warnings      []string                 `json:"warnings"`
	Trigger       map[string]string        `json:"trigger"`
	Execution     map[string]string        `json:"execution,omitempty"`
	Nodes         []map[string]interface{} `json:"nodes"`
	Edges         []map[string]string      `json:"edges"`
}

// aiFewShotConnections are the fictional instances the examples reference.
var aiFewShotConnections = []aiConnectorInstance{
	{ID: "example-crm-pg", Kind: "credential", Provider: "postgres", Name: "example-crm-pg"},
	{ID: "example-lake", Kind: "credential", Provider: "iceberg", Name: "example-lake"},
	{ID: "example-landing", Kind: "credential", Provider: "s3", Name: "example-landing"},
	{ID: "example-events", Kind: "credential", Provider: "kafka", Name: "example-events"},
	{ID: "example-marts", Kind: "credential", Provider: "clickhouse", Name: "example-marts"},
	{ID: "example-shop", Kind: "credential", Provider: "mysql", Name: "example-shop"},
}

func fsNode(id, label, activityType string, config map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"id": id, "label": label, "activityType": activityType, "config": config}
}

func fsEdge(source, target string) map[string]string {
	return map[string]string{"source": source, "target": target}
}

func fsReady(name string, nodes []map[string]interface{}, edges []map[string]string) aiFewShotOutput {
	return aiFewShotOutput{Status: aiPipelineReady, SuggestedName: name, Questions: []string{}, Assumptions: []string{}, Warnings: []string{}, Trigger: map[string]string{"type": "manual"}, Nodes: nodes, Edges: edges}
}

var aiFewShotExamples = []aiFewShotExample{
	{
		Category: "linear",
		Request:  "Pull table crm.accounts from PostgreSQL connection example-crm-pg, keep rows where region equals EMEA, drop duplicate account_id keeping the last one, and write through Iceberg connection example-lake to namespace lake table accounts_emea as silver.",
		Output: fsReady("EMEA accounts to lake", []map[string]interface{}{
			fsNode("n1", "CRM accounts", "postgres.fetch", map[string]interface{}{"connectionId": "example-crm-pg", "table": "crm.accounts"}),
			fsNode("n2", "EMEA only", "transform.filter", map[string]interface{}{"predicate": "r.region === 'EMEA'"}),
			fsNode("n3", "Latest per account", "transform.dedupe", map[string]interface{}{"key": "account_id", "keep": "last"}),
			fsNode("n4", "Lake silver", "sink.iceberg", map[string]interface{}{"connectionId": "example-lake", "namespace": "lake", "table": "accounts_emea"}),
		}, []map[string]string{fsEdge("n1", "n2"), fsEdge("n2", "n3"), fsEdge("n3", "n4")}),
	},
	{
		Category: "branching",
		// Three zones, two of them with a transform: each branch is its own
		// chain from the fork, and every transform feeds its own sink.
		Request: "Consume Kafka connection example-events topic sensor.readings, then fork into three zones: land everything through S3 connection example-landing in bucket landing key sensors/raw.jsonl as bronze; keep only the device_id, temp and ts fields and upsert through PostgreSQL connection example-crm-pg into table ops.sensor_readings on conflict key device_id as silver; and send rows where temp > 90 through ClickHouse connection example-marts to table gold.hot_sensors as gold.",
		Output: fsReady("Sensor medallion fan-out", []map[string]interface{}{
			fsNode("n1", "Sensor readings", "kafka.fetch", map[string]interface{}{"connectionId": "example-events", "topic": "sensor.readings"}),
			fsNode("n2", "Fork", "flow.fork", map[string]interface{}{}),
			fsNode("n3", "Bronze landing", "sink.s3", map[string]interface{}{"connectionId": "example-landing", "bucket": "landing", "key": "sensors/raw.jsonl", "format": "jsonl", "layer": "bronze"}),
			fsNode("n4", "Reading fields", "transform.select", map[string]interface{}{"expression": "({device_id: r.device_id, temp: r.temp, ts: r.ts})"}),
			fsNode("n5", "Silver readings", "sink.postgres", map[string]interface{}{"connectionId": "example-crm-pg", "table": "ops.sensor_readings", "writeMode": "upsert", "conflictKey": "device_id", "layer": "silver"}),
			fsNode("n6", "Hot readings", "transform.filter", map[string]interface{}{"predicate": "r.temp > 90"}),
			fsNode("n7", "Gold mart", "sink.clickhouse", map[string]interface{}{"connectionId": "example-marts", "table": "gold.hot_sensors", "layer": "gold"}),
		}, []map[string]string{fsEdge("n1", "n2"), fsEdge("n2", "n3"), fsEdge("n2", "n4"), fsEdge("n4", "n5"), fsEdge("n2", "n6"), fsEdge("n6", "n7")}),
	},
	{
		// Spark/Flink SQL engines: the transformation is one SELECT over the
		// "source" view, so the graph is only a source and a sink.
		Category: "engine",
		Request:  "Using the Spark SQL engine, read S3 connection example-landing bucket landing key orders/2026.parquet, total the amount per region in SQL, and write through Iceberg connection example-lake to namespace lake table revenue_by_region as gold.",
		Output: func() aiFewShotOutput {
			out := fsReady("Revenue by region (Spark)", []map[string]interface{}{
				fsNode("n1", "Orders", "s3.fetch", map[string]interface{}{"connectionId": "example-landing", "bucket": "landing", "key": "orders/2026.parquet"}),
				fsNode("n2", "Revenue by region", "sink.iceberg", map[string]interface{}{"connectionId": "example-lake", "namespace": "lake", "table": "revenue_by_region"}),
			}, []map[string]string{fsEdge("n1", "n2")})
			out.Execution = map[string]string{"engine": "spark-sql", "transformSql": "SELECT region, SUM(amount) AS revenue FROM source GROUP BY region"}
			return out
		}(),
	},
	{
		Category: "branching",
		Request:  "Combine customers from MySQL connection example-shop table shop.customers with tickets from PostgreSQL connection example-crm-pg table crm.tickets by customer_id as an inner join, and load through ClickHouse connection example-marts into table marts.customer_tickets.",
		Output: fsReady("Customer tickets join", []map[string]interface{}{
			fsNode("n1", "Customers", "mysql.fetch", map[string]interface{}{"connectionId": "example-shop", "table": "shop.customers"}),
			fsNode("n2", "Tickets", "postgres.fetch", map[string]interface{}{"connectionId": "example-crm-pg", "table": "crm.tickets"}),
			fsNode("n3", "Join on customer", "flow.merge", map[string]interface{}{"mergeStrategy": "innerJoin", "joinKey": "customer_id"}),
			fsNode("n4", "Marts", "sink.clickhouse", map[string]interface{}{"connectionId": "example-marts", "table": "marts.customer_tickets"}),
		}, []map[string]string{fsEdge("n1", "n3"), fsEdge("n2", "n3"), fsEdge("n3", "n4")}),
	},
	{
		// Insert mid-chain: the existing dedupe -> sink edge is replaced, not kept.
		Category: "refine",
		Request: `Current pipeline JSON:
{"nodes":[{"id":"orders_src","activityType":"mysql.fetch","config":{"connectionId":"example-shop","table":"shop.orders"}},{"id":"latest","activityType":"transform.dedupe","config":{"key":"order_id","keep":"last"}},{"id":"lake_out","activityType":"sink.iceberg","config":{"connectionId":"example-lake","namespace":"lake","table":"orders"}}],"edges":[{"source":"orders_src","target":"latest"},{"source":"latest","target":"lake_out"}],"trigger":{"type":"manual"}}

Apply this change: Add a filter that keeps rows where total > 0, right before the lake sink. Keep every existing node unchanged.`,
		Output: fsReady("Orders to lake", []map[string]interface{}{
			fsNode("orders_src", "Orders", "mysql.fetch", map[string]interface{}{"connectionId": "example-shop", "table": "shop.orders"}),
			fsNode("latest", "Latest per order", "transform.dedupe", map[string]interface{}{"key": "order_id", "keep": "last"}),
			fsNode("n1", "Positive totals", "transform.filter", map[string]interface{}{"predicate": "r.total > 0"}),
			fsNode("lake_out", "Lake", "sink.iceberg", map[string]interface{}{"connectionId": "example-lake", "namespace": "lake", "table": "orders"}),
		}, []map[string]string{fsEdge("orders_src", "latest"), fsEdge("latest", "n1"), fsEdge("n1", "lake_out")}),
	},
	{
		Category: "clarify",
		Request:  "Move our product catalog into the warehouse every hour.",
		Output: aiFewShotOutput{Status: aiPipelineNeedsInput, Questions: []string{"Which saved connection and table or file holds the product catalog?", "Which warehouse connection and table should receive it?"},
			Assumptions: []string{}, Warnings: []string{}, Trigger: map[string]string{"type": "manual"}, Nodes: []map[string]interface{}{}, Edges: []map[string]string{}},
	},
}

// aiNumCtx is the Ollama context window. Few-shot examples add ~600 prompt
// tokens, so pair AI_FEW_SHOT=true with OLLAMA_NUM_CTX=8192.
func aiNumCtx() int {
	if value, err := strconv.Atoi(strings.TrimSpace(env("OLLAMA_NUM_CTX", "4096"))); err == nil && value >= 2048 {
		return value
	}
	return 4096
}

// aiCallTimeout bounds one Ollama call (OLLAMA_TIMEOUT_SECONDS, default 240).
// qwen3:8b with few-shot on a 4-vCPU node can exceed 4 minutes for a refine.
func aiCallTimeout() time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(env("OLLAMA_TIMEOUT_SECONDS", "240"))); err == nil && seconds >= 30 {
		return time.Duration(seconds) * time.Second
	}
	return 4 * time.Minute
}

// aiTriggerTypes are the trigger types the runtime understands; anything else
// saves but never fires.
var aiTriggerTypes = []string{"manual", "cron", "webhook", "event", "asset"}

// validateAITrigger rejects a planner trigger the runtime would ignore, so the
// repair round can correct it instead of the user saving a pipeline that never
// runs on schedule.
func validateAITrigger(trigger model.Trigger) error {
	known := false
	for _, kind := range aiTriggerTypes {
		known = known || trigger.Type == kind
	}
	if !known {
		return fmt.Errorf("trigger.type %q is not one of %s", trigger.Type, strings.Join(aiTriggerTypes, ", "))
	}
	// Temporal also accepts descriptors such as @daily or "@every 2h", which a
	// refine must keep when the user typed one on the canvas.
	if trigger.Type == "cron" && !strings.HasPrefix(strings.TrimSpace(trigger.Schedule), "@") && len(strings.Fields(trigger.Schedule)) != 5 {
		return fmt.Errorf("cron trigger.schedule %q must have 5 fields: minute hour day-of-month month day-of-week (UTC)", trigger.Schedule)
	}
	return nil
}

// aiRequestedEngine is the SQL engine the user's own words ask for ("" when
// none). For a refine only the requested change counts, not the current
// pipeline JSON in front of it.
func aiRequestedEngine(prompt string) string {
	if i := strings.LastIndex(prompt, "Apply this change: "); i >= 0 {
		prompt = prompt[i+len("Apply this change: "):]
	}
	lower := strings.ToLower(prompt)
	switch {
	case containsAny(lower, []string{"spark sql", "spark-sql", "sparksql"}):
		return "spark-sql"
	case containsAny(lower, []string{"flink sql", "flink-sql", "flinksql"}):
		return "flink-sql"
	}
	return ""
}

// validateAIRequestedEngine sends a ready proposal back for repair when the
// user named a SQL engine but the model left execution out; without it the
// pipeline runs on the default workflow engine instead.
func validateAIRequestedEngine(prompt string, status aiPipelineStatus, execution *model.ExecutionConfig) error {
	engine := aiRequestedEngine(prompt)
	if status != aiPipelineReady || engine == "" || (execution != nil && execution.Engine == engine) {
		return nil
	}
	return fmt.Errorf("the user asked for the %s engine: set execution.engine to %q and put the transformation as one SELECT ... FROM source in execution.transformSql", engine, engine)
}

// aiKeepAlive is how long Ollama keeps the planner model loaded after a call
// (OLLAMA_KEEP_ALIVE, default 30m). Ollama's own default is 5m, after which the
// next request reloads ~5 GB of weights before it can start. Accepts a Go
// duration ("30m", "2h") or a whole number of seconds; a negative number keeps
// the model loaded until Ollama restarts.
func aiKeepAlive() interface{} {
	value := strings.TrimSpace(env("OLLAMA_KEEP_ALIVE", "30m"))
	if seconds, err := strconv.Atoi(value); err == nil {
		return seconds
	}
	if duration, err := time.ParseDuration(value); err == nil && duration > 0 {
		return value
	}
	return "30m"
}

func aiFewShotEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(env("AI_FEW_SHOT", "false")), "true")
}

// aiFewShotCategories picks two example categories for a request.
func aiFewShotCategories(prompt string) []string {
	lower := strings.ToLower(prompt)
	if strings.Contains(prompt, "Current pipeline JSON:") {
		return []string{"refine", "linear"}
	}
	if containsAny(lower, []string{"spark", "flink", "sql engine"}) {
		return []string{"engine", "linear"}
	}
	if containsAny(lower, []string{"fork", "branch", "join", "merge", "combine", " both ", "fan out", "fan-out", "also send", "and also"}) {
		return []string{"branching", "linear"}
	}
	return []string{"linear", "clarify"}
}

// aiFewShotSection renders the selected examples as system-prompt lines.
func aiFewShotSection(prompt string) []string {
	lines := []string{
		`WORKED EXAMPLES: they use fictional example-* connections. Never copy their connections, tables, or fields; always use the AVAILABLE CONNECTOR INSTANCES and the user's own words.`,
	}
	for _, category := range aiFewShotCategories(prompt) {
		for _, example := range aiFewShotExamples {
			if example.Category != category || (category == "branching" && !aiFewShotJoinMatch(prompt, example)) {
				continue
			}
			output, err := json.Marshal(example.Output)
			if err != nil {
				continue
			}
			lines = append(lines, "Example request: "+example.Request, "Example JSON: "+string(output))
			break
		}
	}
	return lines
}

// aiFewShotJoinMatch shows the join example for join/merge wording and the
// fork example otherwise.
func aiFewShotJoinMatch(prompt string, example aiFewShotExample) bool {
	wantsJoin := containsAny(strings.ToLower(prompt), []string{"join", "merge", "combine"})
	isJoin := strings.Contains(example.Request, "join")
	return wantsJoin == isJoin
}
