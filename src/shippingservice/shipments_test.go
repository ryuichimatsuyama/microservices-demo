package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/shippingservice/genproto"
)

func shipRequest(key string) *pb.ShipOrderRequest {
	return &pb.ShipOrderRequest{Address: &pb.Address{StreetAddress: "1 Main St", City: "Tokyo"}, IdempotencyKey: key}
}

// eachStore runs the test with two servers that share one store, like two Pods.
func eachStore(t *testing.T, f func(t *testing.T, a, b *server)) {
	t.Run("redis", func(t *testing.T) {
		addr := miniredis.RunT(t).Addr()
		var servers []*server
		for range 2 {
			s, err := newShipments(addr)
			if err != nil {
				t.Fatal(err)
			}
			servers = append(servers, &server{shipments: s})
		}
		f(t, servers[0], servers[1])
	})
	if endpoint := os.Getenv("DYNAMODB_TEST_ENDPOINT"); endpoint != "" {
		t.Run("dynamodb", func(t *testing.T) {
			client := dynamodb.New(dynamodb.Options{
				Region: "ap-northeast-1", BaseEndpoint: &endpoint,
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
			})
			table := fmt.Sprintf("shipments-%d", time.Now().UnixNano())
			if _, err := client.CreateTable(context.Background(), &dynamodb.CreateTableInput{
				TableName: &table, BillingMode: types.BillingModePayPerRequest,
				AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS}},
				KeySchema:            []types.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash}},
			}); err != nil {
				t.Fatal(err)
			}
			s := dynamoShipments{client, table}
			f(t, &server{shipments: s}, &server{shipments: s})
		})
	}
	t.Run("memory", func(t *testing.T) {
		s := &memoryShipments{}
		f(t, &server{shipments: s}, &server{shipments: s})
	})
}

func TestCanceledShipmentIsNeverShipped(t *testing.T) {
	eachStore(t, func(t *testing.T, a, b *server) {
		ctx := context.Background()
		for range 2 {
			resp, err := a.CancelShipment(ctx, &pb.CancelShipmentRequest{IdempotencyKey: "k1"})
			if err != nil || resp.GetShippedTrackingId() != "" {
				t.Fatalf("resp = %v, err = %v, want canceled", resp, err)
			}
		}
		if _, err := b.ShipOrder(ctx, shipRequest("k1")); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("err = %v, want FailedPrecondition", err)
		}
		if _, err := b.ShipOrder(ctx, shipRequest("k2")); err != nil {
			t.Errorf("another order: %v", err)
		}
	})
}

func TestShippedOrderCannotBeCanceled(t *testing.T) {
	eachStore(t, func(t *testing.T, a, b *server) {
		ctx := context.Background()
		shipped, err := a.ShipOrder(ctx, shipRequest("k1"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := b.CancelShipment(ctx, &pb.CancelShipmentRequest{IdempotencyKey: "k1"})
		if err != nil || resp.GetShippedTrackingId() != shipped.GetTrackingId() {
			t.Errorf("resp = %v, err = %v, want %q", resp, err, shipped.GetTrackingId())
		}
		again, err := b.ShipOrder(ctx, shipRequest("k1"))
		if err != nil || again.GetTrackingId() != shipped.GetTrackingId() {
			t.Errorf("retry = %v, err = %v, want %q", again, err, shipped.GetTrackingId())
		}
	})
}

func TestShipAndCancelAtTheSameTime(t *testing.T) {
	eachStore(t, func(t *testing.T, a, b *server) {
		for i := range 50 {
			key := strings.Repeat("k", i+1)
			var shipErr, cancelErr error
			var resp *pb.CancelShipmentResponse
			var wg sync.WaitGroup
			wg.Go(func() { _, shipErr = a.ShipOrder(context.Background(), shipRequest(key)) })
			wg.Go(func() {
				resp, cancelErr = b.CancelShipment(context.Background(), &pb.CancelShipmentRequest{IdempotencyKey: key})
			})
			wg.Wait()
			if cancelErr != nil {
				t.Fatal(cancelErr)
			}
			if shipped, canceled := shipErr == nil, resp.GetShippedTrackingId() == ""; shipped == canceled {
				t.Fatalf("shipped = %v, canceled = %v, want exactly one", shipped, canceled)
			}
		}
	})
}

// Without the record nobody knows if the order was shipped, so neither may succeed.
func TestShipmentsFailWithoutRedis(t *testing.T) {
	r := miniredis.RunT(t)
	store, err := newShipments(r.Addr())
	if err != nil {
		t.Fatal(err)
	}
	s := &server{shipments: store}
	r.Close()
	if _, err := s.ShipOrder(context.Background(), shipRequest("k1")); status.Code(err) != codes.Unavailable {
		t.Errorf("ShipOrder err = %v, want Unavailable", err)
	}
	if _, err := s.CancelShipment(context.Background(), &pb.CancelShipmentRequest{IdempotencyKey: "k1"}); status.Code(err) != codes.Unavailable {
		t.Errorf("CancelShipment err = %v, want Unavailable", err)
	}
	if _, err := s.GetQuote(context.Background(), &pb.GetQuoteRequest{}); err != nil {
		t.Errorf("GetQuote err = %v, want it to keep working", err)
	}
}

func TestCancelShipmentNeedsKey(t *testing.T) {
	s := &server{shipments: &memoryShipments{}}
	if _, err := s.CancelShipment(context.Background(), &pb.CancelShipmentRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("err = %v, want InvalidArgument", err)
	}
}

func TestNewShipmentsHidesPassword(t *testing.T) {
	if _, err := newShipments("rediss://:secret@example.com:6379/%zz"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v, want an error without the password", err)
	}
}
