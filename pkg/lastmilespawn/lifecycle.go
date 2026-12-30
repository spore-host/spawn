package lastmilespawn

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/spore-host/libs/lifecycle"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// Owner is how the report-mode lifecycle client names itself. It takes no
// lease, so the name appears nowhere in a table.
const Owner = "spawn last mile (report)"

// ReapOwnerBase is how the reap-mode lifecycle client names itself in the
// leases it takes, before ReapOwner makes the name unique to the run.
const ReapOwnerBase = "spawn last mile"

// ReapOwner is ReapOwnerBase made unique to this run, as lagotto's last mile
// names its own (lagotto pkg/idle RunOwner): a lease another run wrote never
// passes for this one's in a log or a refusal. (lifecycle's own client id,
// written with every lease, is what keeps AdoptLease to this Client's.)
func ReapOwner() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%s/%d", ReapOwnerBase, time.Now().UnixNano())
	}
	return ReapOwnerBase + "/" + hex.EncodeToString(b)
}

// TableAPI is the DynamoDB client of one region's lifecycle table.
type TableAPI func(region string) (lifecycle.API, error)

// RegionalTables is TableAPI over cfg: a DynamoDB client per region.
func RegionalTables(cfg aws.Config) TableAPI {
	return func(region string) (lifecycle.API, error) {
		c := cfg.Copy()
		c.Region = region
		return dynamodb.NewFromConfig(c), nil
	}
}

// NewLifecycleReader is the last mile's lifecycle client: each region's
// table through tables, wrapped by ReadOnlyLifecycle with one latch for all
// of them, and the global scope in lifecyclemark.ControlRegion, where spawn's
// creators and the reaper read and write it.
func NewLifecycleReader(tables TableAPI, now func() time.Time) (*lifecycle.Client, *Latch, error) {
	latch := &Latch{What: "read of the " + lifecycle.TableName + " table"}
	c, err := lifecycle.New(lifecycle.Options{
		DynamoDB: func(region string) (lifecycle.API, error) {
			a, err := tables(region)
			if err != nil {
				return nil, err
			}
			return ReadOnlyLifecycle{API: a, Latch: latch}, nil
		},
		ControlRegion: lifecyclemark.ControlRegion,
		Owner:         Owner,
		Now:           now,
	})
	return c, latch, err
}

// NewLifecycleClient is reap mode's lifecycle client (libs#79, spawn#1824):
// each region's table through tables, wrapped by LatchedLifecycle with one
// latch for all of them, its writes passed through, with the global scope in
// lifecyclemark.ControlRegion and owner (ReapOwner) naming it in the leases it
// takes. It is lagotto's last mile's client in reap mode (lagotto cmd
// lastMileTable): libs/lastmile claims through it only what the caller can
// finish (lifecycle ProbeTeardown and ProbeClose first), heartbeats the lease
// before every delete, and ends it (Finish, Suspend or Release) on every
// path, so it never leaves a live lease behind.
func NewLifecycleClient(tables TableAPI, now func() time.Time, owner string) (*lifecycle.Client, *Latch, error) {
	latch := &Latch{What: "read of the " + lifecycle.TableName + " table"}
	c, err := lifecycle.New(lifecycle.Options{
		DynamoDB: func(region string) (lifecycle.API, error) {
			a, err := tables(region)
			if err != nil {
				return nil, err
			}
			return LatchedLifecycle{API: a, Latch: latch}, nil
		},
		ControlRegion: lifecyclemark.ControlRegion,
		Owner:         owner,
		Now:           now,
	})
	return c, latch, err
}

// LatchedLifecycle passes the lifecycle table's reads and writes through,
// and, once IAM has refused one read (Latch), answers the rest of the reads
// itself, as ReadOnlyLifecycle does: a caller without the grant costs one
// denied read per run, not one per region. Its writes are not latched: each
// is one libs/lastmile decided to make, after its probes.
type LatchedLifecycle struct {
	lifecycle.API
	Latch *Latch
}

func (r LatchedLifecycle) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return ReadOnlyLifecycle(r).GetItem(ctx, in, opts...)
}

func (r LatchedLifecycle) Scan(ctx context.Context, in *dynamodb.ScanInput, opts ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	return ReadOnlyLifecycle(r).Scan(ctx, in, opts...)
}

func (r LatchedLifecycle) DescribeTable(ctx context.Context, in *dynamodb.DescribeTableInput, opts ...func(*dynamodb.Options)) (*dynamodb.DescribeTableOutput, error) {
	return ReadOnlyLifecycle(r).DescribeTable(ctx, in, opts...)
}

// ErrNoTableMade is LatchedLifecycle's answer to CreateTable: the last mile
// closes empty lifecycle tables, it never makes one. libs/lastmile does not
// ask (its residue lease waits for a creator to make the control region's
// table, libs/lastmile doc), but a lifecycle write that finds the table gone
// would make it again (lifecycle ensureTable), and a table made by the last
// mile is one more thing for it to leave behind.
var ErrNoTableMade = errors.New("spawn's last mile makes no " + lifecycle.TableName + " table")

// CreateTable refuses: ErrNoTableMade.
func (LatchedLifecycle) CreateTable(context.Context, *dynamodb.CreateTableInput, ...func(*dynamodb.Options)) (*dynamodb.CreateTableOutput, error) {
	return nil, ErrNoTableMade
}

// ReadOnlyLifecycle passes the lifecycle table's reads through and refuses
// its writes with ErrReportOnly, so the last mile changes nothing even if
// libs/lastmile tried. Once IAM has refused one read (Latch), it answers the
// rest itself.
type ReadOnlyLifecycle struct {
	lifecycle.API
	Latch *Latch
}

func (r ReadOnlyLifecycle) latch() *Latch {
	if r.Latch == nil {
		return &Latch{What: "read of the " + lifecycle.TableName + " table"}
	}
	return r.Latch
}

func (r ReadOnlyLifecycle) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	l := r.latch()
	if err := l.Err(); err != nil {
		return nil, err
	}
	out, err := r.API.GetItem(ctx, in, opts...)
	l.Note(err)
	return out, err
}

func (r ReadOnlyLifecycle) Scan(ctx context.Context, in *dynamodb.ScanInput, opts ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	l := r.latch()
	if err := l.Err(); err != nil {
		return nil, err
	}
	out, err := r.API.Scan(ctx, in, opts...)
	l.Note(err)
	return out, err
}

func (r ReadOnlyLifecycle) DescribeTable(ctx context.Context, in *dynamodb.DescribeTableInput, opts ...func(*dynamodb.Options)) (*dynamodb.DescribeTableOutput, error) {
	l := r.latch()
	if err := l.Err(); err != nil {
		return nil, err
	}
	out, err := r.API.DescribeTable(ctx, in, opts...)
	l.Note(err)
	return out, err
}

func (ReadOnlyLifecycle) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, ErrReportOnly
}

func (ReadOnlyLifecycle) UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	return nil, ErrReportOnly
}

func (ReadOnlyLifecycle) DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	return nil, ErrReportOnly
}

func (ReadOnlyLifecycle) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return nil, ErrReportOnly
}

func (ReadOnlyLifecycle) CreateTable(context.Context, *dynamodb.CreateTableInput, ...func(*dynamodb.Options)) (*dynamodb.CreateTableOutput, error) {
	return nil, ErrReportOnly
}

func (ReadOnlyLifecycle) DeleteTable(context.Context, *dynamodb.DeleteTableInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteTableOutput, error) {
	return nil, ErrReportOnly
}
