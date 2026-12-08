package api

import (
	"testing"
	"time"

	"github.com/dataflow-poc/workflow-go/internal/config"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestRetentionStartsWithinMinutesOfStartup(t *testing.T) {
	for i := 0; i < 200; i++ {
		delay := retentionStartDelay()
		if delay < time.Minute || delay >= 5*time.Minute {
			t.Fatalf("first purge after %s; want 1-5 minutes, not the old 24h", delay)
		}
	}
}

func gaugeValue(t *testing.T, gauge prometheus.Gauge) float64 {
	t.Helper()
	var metric dto.Metric
	if err := gauge.Write(&metric); err != nil {
		t.Fatal(err)
	}
	return metric.GetGauge().GetValue()
}

// The purge runs through the RLS-bound application role, skips while another
// replica holds the lock, and records when it last succeeded.
func TestRetentionPurgeRunsOncePerLockAndRecordsSuccess(t *testing.T) {
	ctx, db, app := openPublicEntryFixture(t)
	tenant := uuid.NewString()
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(ctx, `DELETE FROM audit_log WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM tenants WHERE id=$1`, tenant)
	})
	if _, err := db.Pool.Exec(ctx, `INSERT INTO tenants(id,name) VALUES($1,'retention fixture')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO audit_log(tenant_id,action,created_at) VALUES ($1,'old',now()-interval '400 days'),($1,'recent',now())`, tenant); err != nil {
		t.Fatal(err)
	}
	server := &Server{
		DB:                   app,
		Config:               config.Config{AuditRetentionDays: 90, ExecutionRetentionDays: 90, NodeRunRetentionDays: 90, PayloadRetentionDays: 30, OutboxRetentionDays: 30},
		RetentionLastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_retention_last_success"}),
		RetentionFailures:    prometheus.NewCounter(prometheus.CounterOpts{Name: "test_retention_failures"}),
	}
	actions := func() []string {
		rows, err := db.Pool.Query(ctx, `SELECT action FROM audit_log WHERE tenant_id=$1 ORDER BY action`, tenant)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var action string
			if err := rows.Scan(&action); err != nil {
				t.Fatal(err)
			}
			got = append(got, action)
		}
		return got
	}

	holder, err := db.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_lock($1)`, retentionLockKey); err != nil {
		t.Fatal(err)
	}
	if server.purgeAgedData(ctx) {
		t.Fatal("purge ran while another replica held the lock")
	}
	if got := actions(); len(got) != 2 {
		t.Fatalf("audit rows after a skipped purge = %v, want both", got)
	}
	if gaugeValue(t, server.RetentionLastSuccess) != 0 {
		t.Fatal("a skipped purge must not count as a success")
	}
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_unlock($1)`, retentionLockKey); err != nil {
		t.Fatal(err)
	}
	holder.Release()

	before := float64(time.Now().Unix())
	if !server.purgeAgedData(ctx) {
		t.Fatal("purge did not run once the lock was free")
	}
	if got := actions(); len(got) != 1 || got[0] != "recent" {
		t.Fatalf("audit rows after the purge = %v, want only the recent one", got)
	}
	if last := gaugeValue(t, server.RetentionLastSuccess); last < before {
		t.Fatalf("last-success gauge = %v, want at least %v", last, before)
	}
	// The purge released its lock: a second replica can take it now.
	if !server.purgeAgedData(ctx) {
		t.Fatal("the lock was not released after the purge")
	}
}
