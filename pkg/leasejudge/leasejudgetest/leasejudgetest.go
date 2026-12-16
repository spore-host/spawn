// Package leasejudgetest replays the lease writes of libs v0.55.0's
// lifecycle client, which spawn CLIs up to v0.172.0 make, against any
// lifecycle.API (a lifecycletest.Fake), so tests of a mixed fleet judge the
// very items those clients leave (spawn#1705). A build links only one version
// of libs, so the older client cannot be called; its expressions are copied
// here verbatim from libs v0.55.0 lifecycle (creator.go activateOnce,
// backstop.go observeOnce).
package leasejudgetest

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"
)

// v055NoLiveLease is libs v0.55.0's live-lease condition.
const v055NoLiveLease = "(attribute_not_exists(#lease) OR #lease.#heartbeat < :stale)"

// v055Layout is libs v0.55.0's time layout (unchanged since).
const v055Layout = "2006-01-02T15:04:05.000Z"

func s(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
func n(v int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(v, 10)}
}

func key(tool tags.Tool, scope string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": s(lifecycle.ItemKey(tool, scope))}
}

func sentinelAbsent() types.TransactWriteItem {
	return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
		TableName:                aws.String(lifecycle.TableName),
		Key:                      map[string]types.AttributeValue{"pk": s(lifecycle.SentinelKey)},
		ConditionExpression:      aws.String("attribute_not_exists(#pk)"),
		ExpressionAttributeNames: map[string]string{"#pk": "pk"},
	}}
}

// ensureTable makes the lifecycle table when it is absent, as v0.55.0's
// first MarkActive in a region does.
func ensureTable(ctx context.Context, api lifecycle.API) error {
	_, err := api.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(lifecycle.TableName)})
	var nf *types.ResourceNotFoundException
	if !errors.As(err, &nf) {
		return err
	}
	_, err = api.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:            aws.String(lifecycle.TableName),
		AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS}},
		KeySchema:            []types.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash}},
		BillingMode:          types.BillingModePayPerRequest,
	})
	return err
}

// MarkActive is libs v0.55.0's MarkActive of tool in scope at now: ACTIVE,
// epoch+1, idleSince and any stale lease removed, and nothing else touched
// (no pulseAt, lastActivityAt, activeAt or stamps). It fails, as the older
// client's one attempt does, on a live lease or the closing sentinel.
func MarkActive(ctx context.Context, api lifecycle.API, tool tags.Tool, scope string, now time.Time) error {
	if err := ensureTable(ctx, api); err != nil {
		return err
	}
	_, err := api.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		sentinelAbsent(),
		{Update: &types.Update{
			TableName:           aws.String(lifecycle.TableName),
			Key:                 key(tool, scope),
			UpdateExpression:    aws.String("SET #state = :active, #epoch = if_not_exists(#epoch, :zero) + :one, #tool = :tool, #scope = :scope REMOVE #idleSince, #lease"),
			ConditionExpression: aws.String(v055NoLiveLease),
			ExpressionAttributeNames: map[string]string{"#state": "state", "#epoch": "epoch", "#tool": "tool", "#scope": "scope",
				"#idleSince": "idleSince", "#lease": "lease", "#heartbeat": "heartbeat"},
			ExpressionAttributeValues: map[string]types.AttributeValue{":active": s(string(lifecycle.StateActive)), ":zero": n(0), ":one": n(1),
				":tool": s(string(tool)), ":scope": s(scope), ":stale": s(now.Add(-lifecycle.DefaultStaleAfter).UTC().Format(v055Layout))},
		}},
	}})
	return err
}

// ObserveIdle is libs v0.55.0's idle Observe of tool in scope at now, as an
// older reaper made it: IDLE with idleSince (kept if set), any stale lease
// removed, on condition that the epoch is as read, no hold and no live lease.
// It writes nothing over a live lease or an IDLE item that has its
// idleSince, as that client did not.
func ObserveIdle(ctx context.Context, api lifecycle.API, tool tags.Tool, scope string, now time.Time) error {
	if err := ensureTable(ctx, api); err != nil {
		return err
	}
	out, err := api.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(lifecycle.TableName), Key: key(tool, scope), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return err
	}
	stale := now.Add(-lifecycle.DefaultStaleAfter).UTC().Format(v055Layout)
	vals := map[string]types.AttributeValue{":idle": s(string(lifecycle.StateIdle)), ":now": s(now.UTC().Format(v055Layout)),
		":tool": s(string(tool)), ":scope": s(scope), ":stale": s(stale)}
	cond := "attribute_not_exists(#epoch)"
	if out.Item != nil {
		if l, ok := out.Item["lease"].(*types.AttributeValueMemberM); ok {
			if hb, ok := l.Value["heartbeat"].(*types.AttributeValueMemberS); ok && hb.Value >= stale {
				return nil // a teardown is in progress
			}
		}
		if st, ok := out.Item["state"].(*types.AttributeValueMemberS); ok && st.Value == string(lifecycle.StateIdle) {
			if _, ok := out.Item["idleSince"]; ok {
				if _, leased := out.Item["lease"]; !leased {
					return nil // already idle; keep the first idleSince
				}
			}
		}
		if e, ok := out.Item["epoch"].(*types.AttributeValueMemberN); ok {
			cond, vals[":epoch"] = "#epoch = :epoch", e
		}
	}
	_, err = api.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		sentinelAbsent(),
		{Update: &types.Update{
			TableName:           aws.String(lifecycle.TableName),
			Key:                 key(tool, scope),
			UpdateExpression:    aws.String("SET #state = :idle, #idleSince = if_not_exists(#idleSince, :now), #tool = :tool, #scope = :scope REMOVE #lease"),
			ConditionExpression: aws.String(cond + " AND attribute_not_exists(#holds) AND " + v055NoLiveLease),
			ExpressionAttributeNames: map[string]string{"#state": "state", "#idleSince": "idleSince", "#tool": "tool", "#scope": "scope",
				"#lease": "lease", "#epoch": "epoch", "#holds": "holds", "#heartbeat": "heartbeat"},
			ExpressionAttributeValues: vals,
		}},
	}})
	return err
}
