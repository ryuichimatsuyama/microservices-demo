package main

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/genproto"
)

// testStore is an orderStore whose clock and contents tests can change.
type testStore interface {
	orderStore
	passTime(t *testing.T, d time.Duration)
	forgetPayment(t *testing.T, key string)
}

// newTestStore uses DynamoDB Local if its URL is in DYNAMODB_TEST_ENDPOINT, or else Redis.
func newTestStore(t *testing.T) testStore {
	t.Helper()
	if endpoint := os.Getenv("DYNAMODB_TEST_ENDPOINT"); endpoint != "" {
		return newTestDynamo(t, endpoint)
	}
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	return testRedis{redisStore{client}, server}
}

type testRedis struct {
	redisStore
	server *miniredis.Miniredis
}

func (s testRedis) passTime(_ *testing.T, d time.Duration) { s.server.FastForward(d) }

func (s testRedis) forgetPayment(t *testing.T, key string) {
	if err := s.client.HDel(context.Background(), pendingInfoKeyOf(key), "transaction_id").Err(); err != nil {
		t.Fatal(err)
	}
}

type testDynamo struct{ *dynamoStore }

func newTestDynamo(t *testing.T, endpoint string) testDynamo {
	t.Helper()
	ctx := context.Background()
	client := dynamodb.New(dynamodb.Options{
		Region: "ap-northeast-1", BaseEndpoint: &endpoint,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
	table := "orders-" + uuid.NewString()
	// terraform/orders-dynamodb.tf (基盤のリポジトリ) と同じ形にする
	if _, err := client.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName: &table, BillingMode: types.BillingModePayPerRequest,
		AttributeDefinitions: []types.AttributeDefinition{
			{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS},
			{AttributeName: aws.String("queue_name"), AttributeType: types.ScalarAttributeTypeS},
			{AttributeName: aws.String("next_at"), AttributeType: types.ScalarAttributeTypeN},
		},
		KeySchema: []types.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash}},
		GlobalSecondaryIndexes: []types.GlobalSecondaryIndex{{
			IndexName: aws.String(queueIndex),
			KeySchema: []types.KeySchemaElement{
				{AttributeName: aws.String("queue_name"), KeyType: types.KeyTypeHash},
				{AttributeName: aws.String("next_at"), KeyType: types.KeyTypeRange},
			},
			Projection: &types.Projection{ProjectionType: types.ProjectionTypeKeysOnly},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: &table}) })
	return testDynamo{&dynamoStore{client: client, table: table}}
}

// passTime moves the locks back instead of the clock forward.
func (s testDynamo) passTime(t *testing.T, d time.Duration) {
	t.Helper()
	ctx := context.Background()
	out, err := s.client.Scan(ctx, &dynamodb.ScanInput{TableName: &s.table, ConsistentRead: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range out.Items {
		if _, err := s.update(ctx, strOf(item, "pk"), "SET lock_until = lock_until - :d", "attribute_exists(lock_until)",
			dynamoItem{":d": num(d.Milliseconds() + 1)}); err != nil {
			t.Fatal(err)
		}
	}
}

func (s testDynamo) forgetPayment(t *testing.T, key string) {
	in := &dynamodb.UpdateItemInput{
		TableName: &s.table, Key: dynamoItem{"pk": str(orderPK(key))},
		UpdateExpression: aws.String("REMOVE transaction_id"),
	}
	if _, err := s.client.UpdateItem(context.Background(), in); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyOneAttemptGetsTheLock(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := 0
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec, err := s.lock(ctx, "k1", uuid.NewString(), time.Minute)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			if rec != nil {
				got++
			}
		}()
	}
	wg.Wait()
	if got != 1 {
		t.Errorf("%d attempts got the lock, want 1", got)
	}
}

// A late look at the queue must not take a completed order off the mail queue.
func TestDiscardKeepsUnsentMail(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	s.mailDown = true
	if _, err := cs.PlaceOrder(ctx, placeOrderRequest("k1")); err != nil {
		t.Fatal(err)
	}
	if err := cs.recoverOrder(ctx, "k1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := unsentMails(t, cs); n != 1 {
		t.Errorf("unsent emails = %d, want 1", n)
	}
	rec, err := s.store.get(ctx, "k1")
	if err != nil || rec.result == nil {
		t.Errorf("result = %v, err = %v, want the result to be kept", rec, err)
	}
}

// The SDK sends a write again if only its response was lost.
func TestDynamoCompleteAgainAfterLostResponse(t *testing.T) {
	s, ok := newTestStore(t).(testDynamo)
	if !ok {
		t.Skip("DynamoDB only")
	}
	ctx := context.Background()
	if rec, err := s.lock(ctx, "k", "a", time.Minute); err != nil || rec == nil {
		t.Fatalf("lock = %v, %v", rec, err)
	}
	result := &pb.PlaceOrderResponse{Order: &pb.OrderResult{OrderId: "o1"}}
	for i := 0; i < 2; i++ {
		if err := s.complete(ctx, "k", "a", "tx", result, "", time.Now()); err != nil {
			t.Fatalf("complete %d: %v", i+1, err)
		}
	}
	other := &pb.PlaceOrderResponse{Order: &pb.OrderResult{OrderId: "o2"}}
	if err := s.complete(ctx, "k", "b", "tx2", other, "", time.Now()); err != errLockLost {
		t.Fatalf("complete by another attempt = %v, want errLockLost", err)
	}
}
