package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/spore-host/spawn/pkg/pipeline"
)

// notifyPipeline is a one-stage pipeline with the notification email given.
func notifyPipeline(email string) *pipeline.Pipeline {
	return &pipeline.Pipeline{
		PipelineID: "notify-pipeline", PipelineName: "notify", S3Bucket: "my-pipeline-data",
		NotificationEmail: email,
		Stages: []pipeline.Stage{
			{StageID: "only", InstanceType: "t3.micro", InstanceCount: 1, Command: "true"},
		},
	}
}

// recordItem is the Item of a DynamoDB PutItem request body.
func recordItem(t *testing.T, body []byte) map[string]map[string]any {
	t.Helper()
	if len(body) == 0 {
		t.Fatal("the launch wrote no record")
	}
	var req struct {
		Item map[string]map[string]any
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode PutItem: %v\n%s", err, body)
	}
	return req.Item
}

// #1733: `spawn pipeline launch` writes the definition's notification_email
// into the run's record, under the attribute the orchestrator reads, and into
// the definition it uploads. It built the record field by field without it,
// so the orchestrator, which reads the address only from the record, never
// sent a notification.
func TestPipelineLaunchRecordsTheNotificationEmail(t *testing.T) {
	run := launchPipeline(t, notifyPipeline("ops@example.com"), pipelineLease{creates: true})
	if run.err != nil {
		t.Fatalf("launch: %v (calls: %v)", run.err, run.seq)
	}
	item := recordItem(t, run.record)
	if got, _ := item["notification_email"]["S"].(string); got != "ops@example.com" {
		t.Errorf("the run's record has notification_email %v, want ops@example.com; record: %s", item["notification_email"], run.record)
	}
	if got, _ := item["run_id"]["S"].(string); got == "" {
		t.Errorf("the record is not the run's (no run_id): %s", run.record)
	}
	if !bytes.Contains(run.uploaded, []byte(`"notification_email": "ops@example.com"`)) {
		t.Errorf("the uploaded definition lacks the notification email:\n%s", run.uploaded)
	}
	if !strings.Contains(run.stderr, "Notifications: ops@example.com") || !strings.Contains(run.stderr, "confirmation") {
		t.Errorf("launch did not say where notifications go, and that the address must confirm:\n%s", run.stderr)
	}
	if i, j := indexOf(run.seq, "dynamodb:PutItem"), indexOf(run.seq, "lambda:Invoke"); i < 0 || j < i {
		t.Errorf("want the record written, then the orchestrator invoked: %v", run.seq)
	}
}

// Without a notification email the record has no notification_email, and
// launch says nothing of notifications.
func TestPipelineLaunchWithoutANotificationEmail(t *testing.T) {
	run := launchPipeline(t, notifyPipeline(""), pipelineLease{creates: true})
	if run.err != nil {
		t.Fatalf("launch: %v (calls: %v)", run.err, run.seq)
	}
	if v, ok := recordItem(t, run.record)["notification_email"]; ok {
		t.Errorf("a definition without an email wrote notification_email %v", v)
	}
	if strings.Contains(run.stderr, "Notifications:") {
		t.Errorf("launch mentioned notifications for a pipeline without an email:\n%s", run.stderr)
	}
}

func indexOf(seq []string, s string) int {
	for i, v := range seq {
		if v == s {
			return i
		}
	}
	return -1
}
