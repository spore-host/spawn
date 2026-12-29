package instancerole

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spore-host/spawn/pkg/scheduler"
	"gopkg.in/yaml.v3"
)

// ScheduleScanner is the one DynamoDB call ScheduleSource makes.
type ScheduleScanner interface {
	Scan(ctx context.Context, in *dynamodb.ScanInput, optFns ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
}

// ScheduleParamsGetter is the one S3 call ScheduleSource makes.
type ScheduleParamsGetter interface {
	GetObject(ctx context.Context, in *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// ScheduleSource is the schedules `spawn schedule create` writes (#1378): the
// records in scheduler.TableName, and each one's params object, which is where
// the instance profile its members launch with is named.
//
// What counts. A schedule protects the profiles in its params when
// scheduler-handler would launch it if it fired now (ScheduleRecord.FiringAt
// is FiringLaunches, the handler's own check): status active, under its
// max-executions, before its end-after. A paused or cancelled schedule does
// not, and nor does a deleted one (its record is gone). A schedule that has run
// out (max executions reached, or end-after passed) does not either: the
// handler refuses every later firing of it, and no command raises those limits
// on an existing record. A one-time schedule that has already fired still
// counts: the handler would launch it again if EventBridge fired it, and
// keeping a role costs one role.
//
// What it reads in the params: the sweep orchestrator gives each member the
// instance profile named by iam_role, a row's own value over the defaults'
// (lambda/sweep-orchestrator spored.go), and nothing else names one. So
// defaults.iam_role and every row's iam_role are references. The record
// itself names no profile.
//
// It fails, so nothing is deleted, on anything it cannot read completely: a
// Scan error on any page (AccessDenied, throttling, a table gone part-way
// through), a record it cannot decode, and, for a schedule that counts, a
// params object that is missing, unreadable or undecodable. The schedule's ID
// is in the error, so an operator can fix or cancel it.
//
// A table that does not exist is not one of those (#1795): it holds no
// schedule, so it names no profile. ProfileReferences returns ScanSchedules'
// ErrNoScheduleTable for it, which CollectReferences counts as a source read
// in full that names nothing (References.Absent).
type ScheduleSource struct {
	// DB scans Table. Table must be in the account and region the CLI writes
	// schedules to (scheduler.TableRegion).
	DB    ScheduleScanner
	Table string
	// Params returns an S3 client for a schedule's region, where its params
	// bucket is.
	Params func(region string) ScheduleParamsGetter
	// BucketTemplate is the params bucket for a record that names none
	// (written before #804); scheduler.ParamsBucketTemplate when empty.
	BucketTemplate string
	// Now is the time a schedule's limits are checked against.
	Now func() time.Time
}

// NewScheduleSource reads the schedules where `spawn schedule create` writes
// them, with cfg's credentials: the table scheduler.TableName in
// scheduler.TableRegion, and each params object in its schedule's region.
// cfg's own region is not used, so the reaper (wherever it is deployed) and
// the CLI read the same table.
func NewScheduleSource(cfg aws.Config) *ScheduleSource {
	tc := cfg.Copy()
	tc.Region = scheduler.TableRegion
	return &ScheduleSource{
		DB:    dynamodb.NewFromConfig(tc),
		Table: scheduler.TableName,
		Params: func(region string) ScheduleParamsGetter {
			c := cfg.Copy()
			c.Region = region
			return s3.NewFromConfig(c)
		},
		Now: time.Now,
	}
}

// Describe implements ReferenceSource.
func (s *ScheduleSource) Describe() string {
	return fmt.Sprintf("schedules (DynamoDB table %s in %s)", s.Table, scheduler.TableRegion)
}

// ScheduleLabel is how a schedule names itself as a reference.
func ScheduleLabel(id string) string { return "schedule " + id }

// scheduleParams is the params file as scheduler-handler decodes it.
type scheduleParams struct {
	Defaults map[string]interface{}   `yaml:"defaults"`
	Params   []map[string]interface{} `yaml:"params"`
}

// ProfileReferences implements ReferenceSource.
func (s *ScheduleSource) ProfileReferences(ctx context.Context) (map[string][]string, error) {
	if s.DB == nil || s.Params == nil || s.Table == "" || s.Now == nil {
		return nil, errors.New("schedule source is not configured")
	}
	now := s.Now()
	tmpl := s.BucketTemplate
	if tmpl == "" {
		tmpl = scheduler.ParamsBucketTemplate
	}

	records, err := ScanSchedules(ctx, s.DB, s.Table)
	if err != nil {
		return nil, err
	}

	refs := map[string][]string{}
	for i := range records {
		rec := &records[i]
		if rec.FiringAt(now) != scheduler.FiringLaunches {
			continue
		}
		names, err := s.paramsProfiles(ctx, rec, tmpl)
		if err != nil {
			return nil, fmt.Errorf("schedule %s is active but its params cannot be read (fix it or `spawn schedule cancel %s`): %w",
				rec.ScheduleID, rec.ScheduleID, err)
		}
		for _, n := range names {
			refs[n] = append(refs[n], ScheduleLabel(rec.ScheduleID))
		}
	}
	return refs, nil
}

// ErrNoScheduleTable is wrapped by ScanSchedules' error when the schedules
// table does not exist (#1795): DynamoDB answered the first page of the Scan
// with ResourceNotFoundException, before any record was read. That is
// conclusive, not unreadable: no schedule is in a table that is not there.
// `spawn schedule create` never creates the table (scripts/
// setup-schedules-dynamodb.sh does) and writes a schedule's record last,
// undoing its EventBridge schedule and params when that write fails
// (scheduler.Client.CreateSchedule), and scheduler-handler launches only from
// a record. So while the table is absent no schedule exists to launch with
// anything, and the answer is the one an empty table gives.
//
// It is an error, not an empty answer, so that a caller that does not know
// it fails closed. The two that do, CollectReferences and
// pkg/schedulesweep, read it as "no schedules".
var ErrNoScheduleTable = errors.New("the schedules table does not exist, so it holds no schedule")

// ScanSchedules reads every record in table, sorted by schedule ID, with a
// consistent read (a schedule written just before the call must be seen). It
// fails on anything it cannot read completely: a Scan error on any page
// (AccessDenied, throttling, a table gone after the first page), or a record
// it cannot decode or that names no schedule ID. Callers that delete on the
// strength of what is absent from the answer (pkg/schedulesweep) or present
// in it (the role sweep) must treat an error as "nothing may be deleted",
// except ErrNoScheduleTable: the table does not exist, and so holds no
// schedule. Only a typed *types.ResourceNotFoundException on the first page
// is that; the same words in any other error are not.
func ScanSchedules(ctx context.Context, db ScheduleScanner, table string) ([]scheduler.ScheduleRecord, error) {
	if db == nil || table == "" {
		return nil, errors.New("schedule table is not configured")
	}
	var records []scheduler.ScheduleRecord
	p := dynamodb.NewScanPaginator(db, &dynamodb.ScanInput{
		TableName:      aws.String(table),
		ConsistentRead: aws.Bool(true),
	})
	for first := true; p.HasMorePages(); first = false {
		page, err := p.NextPage(ctx)
		var nf *dynamodbtypes.ResourceNotFoundException
		if first && errors.As(err, &nf) {
			return nil, fmt.Errorf("%w: scan %s: %w", ErrNoScheduleTable, table, err)
		}
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", table, err)
		}
		for _, item := range page.Items {
			var rec scheduler.ScheduleRecord
			if err := attributevalue.UnmarshalMap(item, &rec); err != nil {
				return nil, fmt.Errorf("decode a schedule record in %s: %w", table, err)
			}
			if rec.ScheduleID == "" {
				return nil, fmt.Errorf("a schedule record in %s has no schedule_id", table)
			}
			records = append(records, rec)
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].ScheduleID < records[j].ScheduleID })
	return records, nil
}

// paramsProfiles reads one schedule's params and returns every iam_role in it.
func (s *ScheduleSource) paramsProfiles(ctx context.Context, rec *scheduler.ScheduleRecord, tmpl string) ([]string, error) {
	if rec.S3ParamsKey == "" {
		return nil, errors.New("the record names no params key")
	}
	if rec.Region == "" {
		return nil, errors.New("the record names no region")
	}
	bucket := rec.ParamsBucketName(tmpl)
	out, err := s.Params(rec.Region).GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(rec.S3ParamsKey),
	})
	if err != nil {
		return nil, fmt.Errorf("get s3://%s/%s: %w", bucket, rec.S3ParamsKey, err)
	}
	defer func() { _ = out.Body.Close() }()
	var pf scheduleParams
	if err := yaml.NewDecoder(out.Body).Decode(&pf); err != nil {
		return nil, fmt.Errorf("decode s3://%s/%s: %w", bucket, rec.S3ParamsKey, err)
	}
	return ScheduleProfiles(pf.Defaults, pf.Params), nil
}

// ScheduleProfiles are the instance profiles a schedule's params name, the
// ones the role sweep reads as the schedule's references: the defaults'
// iam_role and every row's, the only key the sweep orchestrator gives a
// member its profile by. Each is the name IAM knows it by (an ARN's last
// path element, trimmed), sorted, once. `spawn schedule create` and `spawn
// schedule resume` stamp LastLaunchTagKey on the spawn-instance-* ones before
// they write the schedule's record (spawn#1802), so a sweep that read the
// schedules before that write still keeps their roles.
func ScheduleProfiles(defaults map[string]interface{}, rows []map[string]interface{}) []string {
	var names []string
	add := func(m map[string]interface{}) {
		if v, ok := m["iam_role"].(string); ok {
			if n := normalizeProfileName(v); n != "" {
				names = append(names, n)
			}
		}
	}
	add(defaults)
	for _, row := range rows {
		add(row)
	}
	sort.Strings(names)
	return slices.Compact(names)
}
