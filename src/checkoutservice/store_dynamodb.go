package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"golang.org/x/sync/errgroup"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/genproto"
)

const (
	// 期限を過ぎた記録は、DynamoDBが数日以内に、決まった順序なく消す。
	// 決済の記録 (7日) より結果が先に消えると、決済なしで2回目の注文が成立しうるため、十分に長くする
	orderTTL = 14 * 24 * time.Hour

	queueIndex = "queue"
)

// dynamoStore keeps one item per order, so every change to an order is atomic, and
// can depend on the lock, which is part of the item.
type dynamoStore struct {
	client *dynamodb.Client
	table  string
}

type dynamoItem = map[string]types.AttributeValue

func str(s string) types.AttributeValue { return &types.AttributeValueMemberS{Value: s} }
func num(n int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(n, 10)}
}
func expiry() types.AttributeValue { return num(time.Now().Add(orderTTL).Unix()) }

func strOf(item dynamoItem, name string) string {
	v, _ := item[name].(*types.AttributeValueMemberS)
	if v == nil {
		return ""
	}
	return v.Value
}

const orderPrefix = "order#"

func orderPK(key string) string   { return orderPrefix + key }
func userPK(userID string) string { return "user#" + userID }

func newDynamoStore(ctx context.Context, table string) (orderStore, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithHTTPClient(
		awshttp.NewBuildableClient().WithTimeout(2*time.Second).WithTransportOptions(func(t *http.Transport) {
			// 既定の10本では、注文が重なるたびに接続を作り直し、CPUと時間を使う
			t.MaxIdleConnsPerHost = 100
		})))
	if err != nil {
		return nil, err
	}
	s := &dynamoStore{client: dynamodb.NewFromConfig(cfg), table: table}
	// 権限や表の名前の誤りを、注文を受ける前に見つける
	if _, err := s.item(ctx, orderPK("startup-check")); err != nil {
		return nil, err
	}
	log.Infof("orders are kept in DynamoDB: %s", table)
	return s, nil
}

func (s *dynamoStore) item(ctx context.Context, pk string) (dynamoItem, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: &s.table, Key: dynamoItem{"pk": str(pk)}, ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return nil, err
	}
	return out.Item, nil
}

// update returns false if the condition does not hold.
func (s *dynamoStore) update(ctx context.Context, pk, change, condition string, values dynamoItem) (bool, error) {
	item, err := s.updateAndGet(ctx, pk, change, condition, values, types.ReturnValueNone)
	return item != nil, err
}

// updateAndGet returns nil if the condition does not hold.
func (s *dynamoStore) updateAndGet(ctx context.Context, pk, change, condition string, values dynamoItem, want types.ReturnValue) (dynamoItem, error) {
	in := &dynamodb.UpdateItemInput{
		TableName: &s.table, Key: dynamoItem{"pk": str(pk)},
		UpdateExpression: &change, ExpressionAttributeValues: values, ReturnValues: want,
	}
	if condition != "" {
		in.ConditionExpression = &condition
	}
	out, err := s.client.UpdateItem(ctx, in)
	var failed *types.ConditionalCheckFailedException
	if errors.As(err, &failed) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if out.Attributes == nil {
		return dynamoItem{}, nil
	}
	return out.Attributes, nil
}

func (s *dynamoStore) whileLocked(ctx context.Context, key, token, change string, values dynamoItem) error {
	values[":token"] = str(token)
	held, err := s.update(ctx, orderPK(key), change, "lock_token = :token", values)
	if err == nil && !held {
		return errLockLost
	}
	return err
}

func (s *dynamoStore) lock(ctx context.Context, key, token string, ttl time.Duration) (*orderRecord, error) {
	now := time.Now()
	item, err := s.updateAndGet(ctx, orderPK(key),
		"SET lock_token = :token, lock_until = :until, expires_at = if_not_exists(expires_at, :expires)",
		// 応答だけが失われてSDKが送り直したときに、自分のロックで失敗しないようにする
		"attribute_not_exists(lock_until) OR lock_until < :now OR lock_token = :token",
		dynamoItem{":token": str(token), ":now": num(now.UnixMilli()), ":until": num(now.Add(ttl).UnixMilli()), ":expires": expiry()},
		types.ReturnValueAllNew)
	if err != nil || item == nil {
		return nil, err
	}
	return recordOf(item)
}

func (s *dynamoStore) extend(ctx context.Context, key, token string, ttl time.Duration) (bool, error) {
	err := s.whileLocked(ctx, key, token, "SET lock_until = :until",
		dynamoItem{":until": num(time.Now().Add(ttl).UnixMilli())})
	if err == errLockLost {
		return false, nil
	}
	return err == nil, err
}

func (s *dynamoStore) unlock(ctx context.Context, key, token string) error {
	err := s.whileLocked(ctx, key, token, "REMOVE lock_token, lock_until", dynamoItem{})
	if err == errLockLost {
		return nil
	}
	return err
}

func (s *dynamoStore) get(ctx context.Context, key string) (*orderRecord, error) {
	item, err := s.item(ctx, orderPK(key))
	if err != nil {
		return nil, err
	}
	return recordOf(item)
}

func recordOf(item dynamoItem) (*orderRecord, error) {
	rec := &orderRecord{
		canceled: strOf(item, "canceled_order") != "",
		userID:   strOf(item, "user_id"), email: strOf(item, "email_address"),
		transactionID: strOf(item, "transaction_id"), refundID: strOf(item, "refund_id"),
	}
	if n, ok := item["created_at"].(*types.AttributeValueMemberN); ok {
		created, err := strconv.ParseInt(n.Value, 10, 64)
		if err != nil {
			return nil, err
		}
		rec.created = time.Unix(created, 0)
	}
	var err error
	if rec.result, err = decodeProto(strOf(item, "order_result"), &pb.PlaceOrderResponse{}); err != nil {
		return nil, err
	}
	rec.draft, err = decodeProto(strOf(item, "order_draft"), &pb.OrderResult{})
	return rec, err
}

func (s *dynamoStore) open(ctx context.Context, key, userID string) (*orderRecord, string, string, error) {
	var order, user dynamoItem
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) { order, err = s.item(gctx, orderPK(key)); return })
	g.Go(func() (err error) { user, err = s.item(gctx, userPK(userID)); return })
	if err := g.Wait(); err != nil {
		return nil, "", "", err
	}
	rec, err := recordOf(order)
	return rec, strOf(order, "continues_order"), strOf(user, "last_order"), err
}

func (s *dynamoStore) setContinued(ctx context.Context, key, earlier string) error {
	_, err := s.update(ctx, orderPK(key), "SET continues_order = :earlier, expires_at = :expires", "",
		dynamoItem{":earlier": str(earlier), ":expires": expiry()})
	return err
}

func (s *dynamoStore) savePending(ctx context.Context, key, token string, draft *pb.OrderResult, userID, email string, next time.Time) error {
	encoded, err := encodeProto(draft)
	if err != nil {
		return err
	}
	order := func() error {
		return s.whileLocked(ctx, key, token,
			"SET order_draft = :draft, user_id = :user, email_address = :email, created_at = if_not_exists(created_at, :now), "+
				"queue_name = :queue, next_at = :next, expires_at = :expires",
			dynamoItem{
				":draft": str(encoded), ":user": str(userID), ":email": str(email), ":now": num(time.Now().Unix()),
				":queue": str(string(pendingQueue)), ":next": num(next.Unix()), ":expires": expiry(),
			})
	}
	if userID == "" {
		return order()
	}
	// 片方だけが書けても、両方を書けるまで決済しないので、二重決済にはならない
	var g errgroup.Group
	g.Go(order)
	g.Go(func() error {
		_, err := s.update(ctx, userPK(userID), "SET last_order = :key, expires_at = :expires", "",
			dynamoItem{":key": str(key), ":expires": expiry()})
		return err
	})
	return g.Wait()
}

func (s *dynamoStore) setTransaction(ctx context.Context, key, token, transactionID string) error {
	return s.whileLocked(ctx, key, token, "SET transaction_id = :tx", dynamoItem{":tx": str(transactionID)})
}

func (s *dynamoStore) complete(ctx context.Context, key, token, transactionID string, response *pb.PlaceOrderResponse, email string, next time.Time) error {
	encoded, err := encodeProto(response)
	if err != nil {
		return err
	}
	values := dynamoItem{":result": str(encoded), ":tx": str(transactionID), ":expires": expiry()}
	change := "SET order_result = :result, transaction_id = :tx, expires_at = :expires"
	remove := " REMOVE order_draft, user_id, created_at, lock_token, lock_until"
	if email != "" {
		change += ", email_address = :email, queue_name = :queue, next_at = :next"
		values[":email"], values[":queue"], values[":next"] = str(email), str(string(mailQueue)), num(next.Unix())
	} else {
		remove += ", email_address, queue_name, next_at"
	}
	err = s.whileLocked(ctx, key, token, change+remove, values)
	if err == errLockLost {
		// 応答だけが失われてSDKが送り直すと、1回目の書き込みでロックが外れているため、ここに来る
		if rec, getErr := s.get(ctx, key); getErr == nil && rec.result.GetOrder().GetOrderId() == response.GetOrder().GetOrderId() && rec.result != nil {
			return nil
		}
	}
	return err
}

func (s *dynamoStore) discard(ctx context.Context, key, token string) error {
	discarded, err := s.update(ctx, orderPK(key),
		"REMOVE order_draft, user_id, email_address, created_at, transaction_id, refund_id, queue_name, next_at",
		"lock_token = :token AND (attribute_not_exists(queue_name) OR queue_name = :queue)",
		dynamoItem{":token": str(token), ":queue": str(string(pendingQueue))})
	if err != nil || discarded {
		return err
	}
	item, err := s.item(ctx, orderPK(key))
	if err == nil && strOf(item, "lock_token") != token {
		return errLockLost
	}
	// 完了してメールを待つ注文は、そのまま残す
	return err
}

func (s *dynamoStore) keep(ctx context.Context, key string) error {
	_, err := s.update(ctx, orderPK(key), "SET expires_at = :expires", "", dynamoItem{":expires": expiry()})
	return err
}

func (s *dynamoStore) cancel(ctx context.Context, key, orderID, transactionID string) error {
	_, err := s.update(ctx, orderPK(key),
		"SET canceled_order = :order, transaction_id = :tx, expires_at = :expires", "",
		dynamoItem{":order": str(orderID), ":tx": str(transactionID), ":expires": expiry()})
	return err
}

func (s *dynamoStore) setRefund(ctx context.Context, key, refundID string) error {
	_, err := s.update(ctx, orderPK(key), "SET refund_id = :refund", "", dynamoItem{":refund": str(refundID)})
	return err
}

// due may return orders that have just left the queue. The index is updated a
// little later than the orders.
func (s *dynamoStore) due(ctx context.Context, q queue, now time.Time, limit int) ([]string, error) {
	out, err := s.client.Query(ctx, &dynamodb.QueryInput{
		TableName: &s.table, IndexName: aws.String(queueIndex), Limit: aws.Int32(int32(limit)),
		KeyConditionExpression:    aws.String("queue_name = :queue AND next_at <= :now"),
		ExpressionAttributeValues: dynamoItem{":queue": str(string(q)), ":now": num(now.Unix())},
	})
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(out.Items))
	for _, item := range out.Items {
		key, ok := strings.CutPrefix(strOf(item, "pk"), orderPrefix)
		if !ok {
			return nil, fmt.Errorf("unexpected item in queue %q", q)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func (s *dynamoStore) postpone(ctx context.Context, q queue, key string, next time.Time) error {
	_, err := s.update(ctx, orderPK(key), "SET next_at = :next", "queue_name = :queue",
		dynamoItem{":next": num(next.Unix()), ":queue": str(string(q))})
	return err
}

func (s *dynamoStore) unsentMail(ctx context.Context, key string) (string, error) {
	item, err := s.item(ctx, orderPK(key))
	if err != nil || strOf(item, "queue_name") != string(mailQueue) {
		return "", err
	}
	return strOf(item, "email_address"), nil
}

func (s *dynamoStore) dropMail(ctx context.Context, key string) error {
	_, err := s.update(ctx, orderPK(key), "REMOVE queue_name, next_at, email_address", "queue_name = :queue",
		dynamoItem{":queue": str(string(mailQueue))})
	return err
}
