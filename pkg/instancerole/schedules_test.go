package instancerole

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	awsscheduler "github.com/aws/aws-sdk-go-v2/service/scheduler"
	schedulertypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	"github.com/aws/smithy-go"
	"github.com/spore-host/spawn/pkg/scheduler"
	"github.com/spore-host/spawn/pkg/staging"
	"github.com/spore-host/spawn/pkg/testutil"
)

const schedAccount = "123456789012"

// schedEnv is a Substrate account holding the schedules table, written and
// read by the same code the CLI and the reaper use: scheduler.Client.
// SaveSchedule for the record, staging.UploadScheduleParams for the params,
// NewScheduleSource for the read.
type schedEnv struct {
	t      *testing.T
	env    *testutil.TestEnv
	db     *dynamodb.Client
	sched  *scheduler.Client
	stage  *staging.Client
	source *ScheduleSource
}

func newSchedEnv(t *testing.T, createTable bool) *schedEnv {
	t.Helper()
	env := testutil.SubstrateServer(t)
	e := &schedEnv{
		t: t, env: env, db: env.DynamoClient(),
		sched:  scheduler.NewClient(env.AWSConfig, "", "", schedAccount),
		stage:  staging.NewClient(env.AWSConfig, schedAccount),
		source: NewScheduleSource(env.AWSConfig),
	}
	if createTable {
		// The key schema of deployment/cloudformation/schedules-tables.yaml.
		if _, err := e.db.CreateTable(context.Background(), &dynamodb.CreateTableInput{
			TableName:   aws.String(scheduler.TableName),
			BillingMode: dynamodbtypes.BillingModePayPerRequest,
			AttributeDefinitions: []dynamodbtypes.AttributeDefinition{
				{AttributeName: aws.String("schedule_id"), AttributeType: dynamodbtypes.ScalarAttributeTypeS},
			},
			KeySchema: []dynamodbtypes.KeySchemaElement{
				{AttributeName: aws.String("schedule_id"), KeyType: dynamodbtypes.KeyTypeHash},
			},
		}); err != nil {
			t.Fatalf("create schedules table: %v", err)
		}
	}
	return e
}

// schedule writes an active recurring schedule whose params are pf, as
// `spawn schedule create` does, and returns its record for adjustment.
// upload=false leaves the params object missing.
func (e *schedEnv) schedule(id string, pf map[string]interface{}, upload bool, adjust func(*scheduler.ScheduleRecord)) {
	e.t.Helper()
	ctx := context.Background()
	rec := &scheduler.ScheduleRecord{
		ScheduleID: id, UserID: schedAccount, CreatedAt: time.Now(), UpdatedAt: time.Now(),
		ScheduleExpression: "cron(0 2 1 * ? *)", ScheduleType: string(scheduler.ScheduleTypeRecurring),
		Region: "us-east-1", AWSAccountID: "111122223333",
		Status: string(scheduler.ScheduleStatusActive), NextExecutionTime: time.Now().Add(30 * 24 * time.Hour),
		S3ParamsKey: "schedules/" + id + "/params.yaml",
	}
	if upload {
		b, err := json.Marshal(pf)
		if err != nil {
			e.t.Fatal(err)
		}
		p := filepath.Join(e.t.TempDir(), "params.json")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			e.t.Fatal(err)
		}
		bucket, key, _, _, err := e.stage.UploadScheduleParams(ctx, p, id, rec.Region)
		if err != nil {
			e.t.Fatalf("upload params: %v", err)
		}
		rec.S3ParamsBucket, rec.S3ParamsKey = bucket, key
	}
	if adjust != nil {
		adjust(rec)
	}
	if err := e.sched.SaveSchedule(ctx, rec); err != nil {
		e.t.Fatalf("save schedule: %v", err)
	}
}

// sweep collects the schedule references and runs a reap sweep over roles,
// every one of them otherwise deletable, returning kept name -> reason and
// the deleted names.
func (e *schedEnv) sweep(roles ...string) (map[string]string, []string, error) {
	e.t.Helper()
	refs, err := CollectReferences(context.Background(), e.source)
	if err != nil {
		return nil, nil, err
	}
	f := &fakeIAM{roles: map[string]*fakeRole{}}
	for _, r := range roles {
		f.roles[r] = oldRole()
	}
	res, err := Sweep(context.Background(), f, map[string]bool{}, refs, time.Now(), true)
	if err != nil {
		e.t.Fatal(err)
	}
	kept := map[string]string{}
	var deleted []string
	for _, d := range res.Decisions {
		if d.Deleted {
			deleted = append(deleted, d.Name)
		} else {
			kept[d.Name] = d.Reason
		}
	}
	sort.Strings(deleted)
	return kept, deleted, nil
}

func params(defaultsRole string, rowRoles ...string) map[string]interface{} {
	d := map[string]interface{}{"instance_type": "t3.micro"}
	if defaultsRole != "" {
		d["iam_role"] = defaultsRole
	}
	rows := []map[string]interface{}{{"x": 0}}
	for i, r := range rowRoles {
		rows = append(rows, map[string]interface{}{"x": i + 1, "iam_role": r})
	}
	return map[string]interface{}{"defaults": d, "params": rows}
}

// Gate (#1378): an idle spawn-instance-* role named by an enabled schedule is
// kept, whether the defaults or a row names it, and the report says which
// schedule. A paused, cancelled or run-out schedule protects nothing.
func TestScheduleReferencedRolesAreKept(t *testing.T) {
	e := newSchedEnv(t, true)
	e.schedule("sched-defaults", params("spawn-instance-dflt"), true, nil)
	// ensureDetachedInstanceProfile seeds the shared profile into defaults
	// when a row has no iam_role of its own.
	e.schedule("sched-row", params(SharedProfileName, "spawn-instance-row"), true, nil)
	e.schedule("sched-paused", params("spawn-instance-paused"), true, func(r *scheduler.ScheduleRecord) {
		r.Status = string(scheduler.ScheduleStatusPaused)
	})
	e.schedule("sched-cancelled", params("spawn-instance-cancelled"), true, func(r *scheduler.ScheduleRecord) {
		r.Status = string(scheduler.ScheduleStatusCancelled)
	})
	e.schedule("sched-maxed", params("spawn-instance-maxed"), true, func(r *scheduler.ScheduleRecord) {
		r.MaxExecutions, r.ExecutionCount = 3, 3
	})
	e.schedule("sched-ended", params("spawn-instance-ended"), true, func(r *scheduler.ScheduleRecord) {
		r.EndAfter = time.Now().Add(-time.Hour)
	})

	kept, deleted, err := e.sweep("spawn-instance-dflt", "spawn-instance-row", "spawn-instance-paused",
		"spawn-instance-cancelled", "spawn-instance-maxed", "spawn-instance-ended", "spawn-instance-idle")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := kept["spawn-instance-dflt"], "referenced by schedule sched-defaults"; got != want {
		t.Errorf("role named by an enabled schedule's defaults: kept for %q, want %q", got, want)
	}
	if got, want := kept["spawn-instance-row"], "referenced by schedule sched-row"; got != want {
		t.Errorf("role named by an enabled schedule's row: kept for %q, want %q", got, want)
	}
	want := []string{"spawn-instance-cancelled", "spawn-instance-ended", "spawn-instance-idle", "spawn-instance-maxed", "spawn-instance-paused"}
	if strings.Join(deleted, ",") != strings.Join(want, ",") {
		t.Errorf("deleted %q, want %q (kept: %v)", deleted, want, kept)
	}
}

// Gate (#1378): the same role, idle, is kept while its schedule is active and
// deleted once the schedule is paused or deleted.
func TestDisablingAScheduleReleasesItsRole(t *testing.T) {
	const role = "spawn-instance-weekly"
	for _, c := range []struct {
		name    string
		disable func(e *schedEnv)
	}{
		{"paused", func(e *schedEnv) {
			e.schedule("sched-weekly", params(role), true, func(r *scheduler.ScheduleRecord) {
				r.Status = string(scheduler.ScheduleStatusPaused)
			})
		}},
		{"deleted", func(e *schedEnv) {
			if _, err := e.db.DeleteItem(context.Background(), &dynamodb.DeleteItemInput{
				TableName: aws.String(scheduler.TableName),
				Key:       map[string]dynamodbtypes.AttributeValue{"schedule_id": &dynamodbtypes.AttributeValueMemberS{Value: "sched-weekly"}},
			}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newSchedEnv(t, true)
			e.schedule("sched-weekly", params(role), true, nil)
			kept, deleted, err := e.sweep(role)
			if err != nil {
				t.Fatal(err)
			}
			if len(deleted) != 0 || kept[role] != "referenced by schedule sched-weekly" {
				t.Fatalf("active: deleted %q, kept %v; want it kept as referenced", deleted, kept)
			}
			c.disable(e)
			kept, deleted, err = e.sweep(role)
			if err != nil {
				t.Fatal(err)
			}
			if len(deleted) != 1 || deleted[0] != role {
				t.Errorf("%s schedule: deleted %q, kept %v; want %s deleted", c.name, deleted, kept, role)
			}
		})
	}
}

// Gate (#1378): an enabled schedule whose params object is missing makes the
// whole collection fail, so no role is deleted; the error names the schedule.
// A paused schedule's missing params do not matter: nothing would launch from
// them. (A schedules table that is not there is not a failure: #1795,
// TestMissingScheduleTableIsNoSchedules.)
func TestScheduleReferencesFailClosedOnSubstrate(t *testing.T) {
	t.Run("missing params object", func(t *testing.T) {
		e := newSchedEnv(t, true)
		e.schedule("sched-ok", params("spawn-instance-a"), true, nil)
		e.schedule("sched-lost", nil, false, func(r *scheduler.ScheduleRecord) {
			r.S3ParamsBucket = "spawn-schedules-us-east-1"
		})
		_, _, err := e.sweep("spawn-instance-idle")
		if err == nil || !strings.Contains(err.Error(), "sched-lost") {
			t.Errorf("a missing params object gave %v, want an error naming sched-lost", err)
		}
	})
	t.Run("missing params of a paused schedule", func(t *testing.T) {
		e := newSchedEnv(t, true)
		e.schedule("sched-lost", nil, false, func(r *scheduler.ScheduleRecord) {
			r.S3ParamsBucket = "spawn-schedules-us-east-1"
			r.Status = string(scheduler.ScheduleStatusPaused)
		})
		if _, deleted, err := e.sweep("spawn-instance-idle"); err != nil || len(deleted) != 1 {
			t.Errorf("paused schedule with no params: deleted %q, err %v; want the idle role deleted", deleted, err)
		}
	})
}

// Gate (#1795): on real DynamoDB, a schedules table that does not exist is
// read in full and names nothing: the collection succeeds, says the table is
// absent, and the sweep deletes an idle role, as an empty table lets it.
// Before, every account that had never run `spawn schedule create` kept its
// roles forever.
func TestMissingScheduleTableIsNoSchedules(t *testing.T) {
	e := newSchedEnv(t, false)
	refs, err := CollectReferences(context.Background(), e.source)
	if err != nil {
		t.Fatalf("a missing schedules table gave %v, want no schedules", err)
	}
	if got, want := strings.Join(refs.Absent(), ","), e.source.Describe(); got != want {
		t.Errorf("Absent() = %q, want %q", got, want)
	}
	if got := strings.Join(refs.Sources(), ","); got != e.source.Describe() {
		t.Errorf("Sources() = %q, want the schedules counted as read", got)
	}
	_, deleted, err := e.sweep("spawn-instance-idle")
	if err != nil || strings.Join(deleted, ",") != "spawn-instance-idle" {
		t.Errorf("deleted %q, err %v; want the idle role deleted", deleted, err)
	}
}

// Gate (#1795): the race. A "not found" read can only be wrong if a schedule
// naming a role exists while its table does not, and none can. On real
// DynamoDB and EventBridge Scheduler: `spawn schedule create`'s write of the
// record into a missing table fails with the same typed not-found the sweep
// reads, and CreateSchedule then removes the EventBridge schedule and the
// params it made, so nothing is left that could fire (scheduler-handler
// launches only from a record). A read of the missing table at that moment
// is the truth: no schedule names the role. Once the table exists and the
// schedule is created, the next read keeps the role.
func TestNoScheduleNamesARoleWhileItsTableIsMissing(t *testing.T) {
	const role = "spawn-instance-weekly"
	ctx := context.Background()
	e := newSchedEnv(t, false)
	sched := scheduler.NewClient(e.env.AWSConfig,
		"arn:aws:lambda:us-east-1:"+schedAccount+":function:scheduler-handler",
		"arn:aws:iam::"+schedAccount+":role/scheduler-role", schedAccount)
	eb := awsscheduler.NewFromConfig(e.env.AWSConfig)
	s3c := s3.NewFromConfig(e.env.AWSConfig)

	create := func(id string) (*scheduler.ScheduleRecord, error) {
		b, err := json.Marshal(params(role))
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "params.json")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		bucket, key, _, _, err := e.stage.UploadScheduleParams(ctx, p, id, "us-east-1")
		if err != nil {
			t.Fatalf("upload params: %v", err)
		}
		rec := &scheduler.ScheduleRecord{
			ScheduleID: id, UserID: schedAccount, ScheduleName: id,
			ScheduleExpression: "cron(0 2 ? * 1 *)", ScheduleType: string(scheduler.ScheduleTypeRecurring), Timezone: "UTC",
			Region: "us-east-1", AWSAccountID: "111122223333", Status: string(scheduler.ScheduleStatusActive),
			S3ParamsBucket: bucket, S3ParamsKey: key,
		}
		_, err = sched.CreateSchedule(ctx, rec)
		return rec, err
	}

	// No table: the create fails on the record, and leaves nothing behind.
	rec, err := create("sched-20261229-010101")
	var nf *dynamodbtypes.ResourceNotFoundException
	if !errors.As(err, &nf) {
		t.Fatalf("CreateSchedule with no table: %v, want DynamoDB's ResourceNotFoundException", err)
	}
	_, err = eb.GetSchedule(ctx, &awsscheduler.GetScheduleInput{Name: aws.String(rec.ScheduleID)})
	var ebnf *schedulertypes.ResourceNotFoundException
	if !errors.As(err, &ebnf) {
		t.Errorf("the failed create left its EventBridge schedule (GetSchedule: %v): it could fire", err)
	}
	if _, err := s3c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(rec.S3ParamsBucket), Key: aws.String(rec.S3ParamsKey)}); err == nil {
		t.Errorf("the failed create left its params s3://%s/%s", rec.S3ParamsBucket, rec.S3ParamsKey)
	}
	refs, err := CollectReferences(ctx, e.source)
	if err != nil || len(refs.Absent()) != 1 || refs.For(role) != nil {
		t.Fatalf("read after the failed create: refs for %s %v, absent %v, err %v; want the table absent and no reference",
			role, refs.For(role), refs.Absent(), err)
	}

	// The table is created (scripts/setup-schedules-dynamodb.sh), then the
	// schedule: the next read sees it, and keeps the role.
	if _, err := e.db.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:            aws.String(scheduler.TableName),
		BillingMode:          dynamodbtypes.BillingModePayPerRequest,
		AttributeDefinitions: []dynamodbtypes.AttributeDefinition{{AttributeName: aws.String("schedule_id"), AttributeType: dynamodbtypes.ScalarAttributeTypeS}},
		KeySchema:            []dynamodbtypes.KeySchemaElement{{AttributeName: aws.String("schedule_id"), KeyType: dynamodbtypes.KeyTypeHash}},
	}); err != nil {
		t.Fatalf("create schedules table: %v", err)
	}
	if _, err := create("sched-20261229-020202"); err != nil {
		t.Fatalf("CreateSchedule with the table: %v", err)
	}
	kept, deleted, err := e.sweep(role)
	if err != nil || len(deleted) != 0 || kept[role] != "referenced by schedule sched-20261229-020202" {
		t.Errorf("after the table and schedule exist: deleted %q, kept %v, err %v; want %s kept as referenced", deleted, kept, err, role)
	}
}

// scripted is a ScheduleScanner returning pages, then failing with err.
type scripted struct {
	pages [][]map[string]dynamodbtypes.AttributeValue
	err   error
	calls int
}

func (s *scripted) Scan(_ context.Context, in *dynamodb.ScanInput, _ ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	s.calls++
	if !aws.ToBool(in.ConsistentRead) {
		return nil, errors.New("eventually consistent scan: a schedule written just now could be missed")
	}
	i := s.calls - 1
	if i >= len(s.pages) {
		return nil, s.err
	}
	out := &dynamodb.ScanOutput{Items: s.pages[i]}
	if i < len(s.pages)-1 || s.err != nil {
		out.LastEvaluatedKey = map[string]dynamodbtypes.AttributeValue{"schedule_id": &dynamodbtypes.AttributeValueMemberS{Value: "next"}}
	}
	return out, nil
}

// Gate (#1378): AccessDenied on the table, or a failure on a later page, is a
// failed collection, never the schedules read so far. So is a not-found
// that is not the first page's typed ResourceNotFoundException (#1795): the
// table gone part-way through a scan is a partial read, and the words alone,
// in a string or a generic API error, are not DynamoDB saying the table does
// not exist.
func TestScheduleReferencesFailClosedOnScanErrors(t *testing.T) {
	paused, err := attributevalue.MarshalMap(scheduler.ScheduleRecord{ScheduleID: "sched-p", Status: "paused"})
	if err != nil {
		t.Fatal(err)
	}
	src := func(s *scripted) *ScheduleSource {
		return &ScheduleSource{DB: s, Table: scheduler.TableName, Now: time.Now,
			Params: func(string) ScheduleParamsGetter { t.Fatal("read params of a paused schedule"); return nil }}
	}
	notFound := &dynamodbtypes.ResourceNotFoundException{Message: aws.String("Requested resource not found")}
	for name, s := range map[string]*scripted{
		"access denied":           {err: errors.New("AccessDeniedException: not authorized to perform dynamodb:Scan")},
		"access denied (typed)":   {err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform dynamodb:Scan"}},
		"second page":             {pages: [][]map[string]dynamodbtypes.AttributeValue{{paused}}, err: errors.New("ProvisionedThroughputExceededException")},
		"undecodable row":         {pages: [][]map[string]dynamodbtypes.AttributeValue{{{"schedule_id": &dynamodbtypes.AttributeValueMemberN{Value: "1"}, "created_at": &dynamodbtypes.AttributeValueMemberBOOL{Value: true}}}}},
		"not found on page two":   {pages: [][]map[string]dynamodbtypes.AttributeValue{{paused}}, err: notFound},
		"not found, as text":      {err: errors.New("ResourceNotFoundException: Requested resource not found")},
		"not found, generic code": {err: &smithy.GenericAPIError{Code: "ResourceNotFoundException", Message: "Requested resource not found"}},
		"network":                 {err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := CollectReferences(context.Background(), src(s))
			var re *ReferencesError
			if !errors.As(err, &re) {
				t.Errorf("%s: collected references anyway (err %v)", name, err)
			}
			if errors.Is(err, ErrNoScheduleTable) {
				t.Errorf("%s: read as a missing table: %v", name, err)
			}
		})
	}
	ok := &scripted{pages: [][]map[string]dynamodbtypes.AttributeValue{{paused}, {paused}}}
	if _, err := CollectReferences(context.Background(), src(ok)); err != nil || ok.calls != 2 {
		t.Errorf("two clean pages: err %v after %d scans, want nil after 2", err, ok.calls)
	}
}

// Gate (#1795): DynamoDB's typed ResourceNotFoundException on the first page,
// before any record was read, is a table that does not exist. ScanSchedules
// says so (ErrNoScheduleTable, still an error to a caller that does not ask),
// and CollectReferences counts the source as read, naming nothing, and lists
// it in Absent.
func TestScheduleTableNotFoundIsNoSchedules(t *testing.T) {
	notFound := &dynamodbtypes.ResourceNotFoundException{Message: aws.String("Requested resource not found")}
	s := &scripted{err: notFound}
	if recs, err := ScanSchedules(context.Background(), s, scheduler.TableName); !errors.Is(err, ErrNoScheduleTable) || recs != nil {
		t.Fatalf("ScanSchedules = %v, %v; want ErrNoScheduleTable and no records", recs, err)
	}
	src := &ScheduleSource{DB: &scripted{err: notFound}, Table: scheduler.TableName, Now: time.Now,
		Params: func(string) ScheduleParamsGetter { t.Fatal("read params with no table"); return nil }}
	refs, err := CollectReferences(context.Background(), src)
	if err != nil {
		t.Fatalf("a missing table failed the collection: %v", err)
	}
	if got := strings.Join(refs.Absent(), ","); got != src.Describe() {
		t.Errorf("Absent() = %q, want %q", got, src.Describe())
	}
	if refs.For("spawn-instance-x") != nil {
		t.Errorf("a missing table names %v", refs.For("spawn-instance-x"))
	}
	// Collected, so Sweep runs on it rather than refusing.
	if _, err := Sweep(context.Background(), &fakeIAM{roles: map[string]*fakeRole{}}, map[string]bool{}, refs, time.Now(), false); err != nil {
		t.Errorf("Sweep refused references from a missing table: %v", err)
	}
}

// ScheduleProfiles are what the sweep reads as a schedule's references, and
// what `spawn schedule create` stamps and stores (spawn#1802): the defaults'
// iam_role and every row's, each by the name IAM knows it by, sorted, once.
// A value that is not a non-empty string names nothing.
func TestScheduleProfiles(t *testing.T) {
	got := ScheduleProfiles(
		map[string]interface{}{"iam_role": "spawn-instance-b", "instance_type": "t3.micro"},
		[]map[string]interface{}{
			{"x": 0},
			{"iam_role": "arn:aws:iam::111122223333:instance-profile/spawn-instance-a"},
			{"iam_role": " spawn-instance-b "},
			{"iam_role": ""},
			{"iam_role": 7},
			{"iam_role": SharedProfileName},
		})
	want := []string{"spawn-instance-a", "spawn-instance-b", SharedProfileName}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("ScheduleProfiles = %v, want %v", got, want)
	}
	if got := ScheduleProfiles(nil, nil); len(got) != 0 {
		t.Errorf("ScheduleProfiles of no params = %v, want none", got)
	}
}
