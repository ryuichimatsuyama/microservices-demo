package main

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/frontend/genproto"
)

var (
	// リリース中の接続の失敗に備えて送り直すまでの間隔。数が回数の上限になる
	orderRetryDelays = []time.Duration{500 * time.Millisecond, time.Second}
	// 最初の注文からこの時間が過ぎたら送り直さない。遅延の障害で、お客様をさらに待たせないため
	orderRetryWindow = 3 * time.Second
)

// placeOrder sends the order again when checkoutservice could not be reached.
// Every attempt has the same idempotency key, so the customer is charged once.
func placeOrder(ctx context.Context, log logrus.FieldLogger, client pb.CheckoutServiceClient, req *pb.PlaceOrderRequest) (*pb.PlaceOrderResponse, error) {
	start := time.Now()
	for attempt := 0; ; attempt++ {
		order, err := client.PlaceOrder(ctx, req)
		if status.Code(err) != codes.Unavailable || req.GetIdempotencyKey() == "" ||
			attempt >= len(orderRetryDelays) || time.Since(start)+orderRetryDelays[attempt] > orderRetryWindow {
			return order, err
		}
		log.WithField("error", err).WithField("attempt", attempt+1).Warn("order failed, trying again")
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(orderRetryDelays[attempt]):
		}
	}
}
