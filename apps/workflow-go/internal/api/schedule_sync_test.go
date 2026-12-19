package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dataflow-poc/workflow-go/internal/model"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// fakeScheduleClient records schedule calls. Only the methods syncSchedule
// uses are implemented; the embedded interfaces panic on anything else.
type fakeScheduleClient struct {
	client.ScheduleClient
	schedules map[string]client.ScheduleOptions
	deleteErr error
}

type fakeScheduleHandle struct {
	client.ScheduleHandle
	owner *fakeScheduleClient
	id    string
}

type fakeTemporal struct {
	client.Client
	schedules *fakeScheduleClient
}

func (f fakeTemporal) ScheduleClient() client.ScheduleClient { return f.schedules }

func (f *fakeScheduleClient) Create(_ context.Context, options client.ScheduleOptions) (client.ScheduleHandle, error) {
	if _, exists := f.schedules[options.ID]; exists {
		return nil, errors.New("schedule already exists")
	}
	f.schedules[options.ID] = options
	return fakeScheduleHandle{owner: f, id: options.ID}, nil
}

func (f *fakeScheduleClient) GetHandle(_ context.Context, id string) client.ScheduleHandle {
	return fakeScheduleHandle{owner: f, id: id}
}

func (h fakeScheduleHandle) Delete(context.Context) error {
	if h.owner.deleteErr != nil {
		return h.owner.deleteErr
	}
	if _, exists := h.owner.schedules[h.id]; !exists {
		return serviceerror.NewNotFound("schedule not found")
	}
	delete(h.owner.schedules, h.id)
	return nil
}

func scheduleFixture() (*Server, *fakeScheduleClient) {
	schedules := &fakeScheduleClient{schedules: map[string]client.ScheduleOptions{}}
	return &Server{Temporal: map[string]client.Client{"test": fakeTemporal{schedules: schedules}, "prod": fakeTemporal{schedules: schedules}}}, schedules
}

func cronVersion(trigger model.Trigger) model.PipelineDefinition {
	return model.PipelineDefinition{ID: "orders", TenantID: "t1", Trigger: trigger,
		Nodes: []model.Node{{ID: "source", Type: "source", ActivityType: "http.fetch"}, {ID: "sink", Type: "sink", ActivityType: "sink.postgres"}}}
}

// Activating a version that is not cron removed nothing, so the previous
// version's cron schedule kept running the old definition.
func TestActivatingANonCronVersionRemovesTheCronSchedule(t *testing.T) {
	ctx := context.Background()
	for _, trigger := range []model.Trigger{{Type: "manual"}, {Type: "webhook", Path: "orders-hook"}, {Type: "event", Topic: "orders.ready"}, {Type: "asset", AssetURN: "urn:orders"}} {
		t.Run(trigger.Type, func(t *testing.T) {
			s, schedules := scheduleFixture()
			if err := s.syncSchedule(ctx, cronVersion(model.Trigger{Type: "cron", Schedule: "0 * * * *"}), "row-1", model.EnvironmentTest); err != nil {
				t.Fatal(err)
			}
			if _, ok := schedules.schedules[scheduleID("orders", model.EnvironmentTest)]; !ok {
				t.Fatal("the cron version was not scheduled")
			}
			if err := s.syncSchedule(ctx, cronVersion(trigger), "row-2", model.EnvironmentTest); err != nil {
				t.Fatal(err)
			}
			if len(schedules.schedules) != 0 {
				t.Fatalf("schedules left after activating a %s version: %v", trigger.Type, schedules.schedules)
			}
		})
	}
}

func TestActivatingACronVersionReplacesTheScheduleInItsEnvironmentOnly(t *testing.T) {
	ctx := context.Background()
	s, schedules := scheduleFixture()
	for _, env := range []model.Environment{model.EnvironmentTest, model.EnvironmentProd} {
		if err := s.syncSchedule(ctx, cronVersion(model.Trigger{Type: "cron", Schedule: "0 * * * *"}), "row-1", env); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.syncSchedule(ctx, cronVersion(model.Trigger{Type: "cron", Schedule: "*/5 * * * *"}), "row-2", model.EnvironmentTest); err != nil {
		t.Fatal(err)
	}
	test := schedules.schedules[scheduleID("orders", model.EnvironmentTest)]
	if got := test.Spec.CronExpressions; len(got) != 1 || got[0] != "*/5 * * * *" {
		t.Fatalf("test schedule = %v, want the new version's", got)
	}
	if args := test.Action.(*client.ScheduleWorkflowAction).Args; args[0].(model.WorkflowInput).PipelineRowID != "row-2" {
		t.Fatalf("test schedule runs %v, want row-2", args)
	}
	prod := schedules.schedules[scheduleID("orders", model.EnvironmentProd)]
	if got := prod.Spec.CronExpressions; len(got) != 1 || got[0] != "0 * * * *" {
		t.Fatalf("prod schedule = %v; activating in test must not touch it", got)
	}
}

// A failed delete used to be ignored, leaving the old schedule firing while
// activation reported success.
func TestScheduleDeleteFailureFailsActivation(t *testing.T) {
	s, schedules := scheduleFixture()
	schedules.deleteErr = errors.New("temporal unavailable")
	err := s.syncSchedule(context.Background(), cronVersion(model.Trigger{Type: "manual"}), "row-2", model.EnvironmentTest)
	if err == nil || !strings.Contains(err.Error(), "temporal unavailable") {
		t.Fatalf("syncSchedule = %v, want the delete failure", err)
	}
}

func TestSyncScheduleWithoutATemporalClientIsAnError(t *testing.T) {
	s := &Server{}
	if err := s.syncSchedule(context.Background(), cronVersion(model.Trigger{Type: "manual"}), "row", model.EnvironmentTest); err == nil {
		t.Fatal("want an error naming the missing Temporal client, not a panic or silent success")
	}
}
