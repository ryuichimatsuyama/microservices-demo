package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/frontend/genproto"
)

type fakeCheckout struct {
	results []codes.Code
	delay   time.Duration
	keys    []string
}

func (f *fakeCheckout) PlaceOrder(_ context.Context, req *pb.PlaceOrderRequest, _ ...grpc.CallOption) (*pb.PlaceOrderResponse, error) {
	time.Sleep(f.delay)
	code := f.results[min(len(f.keys), len(f.results)-1)]
	f.keys = append(f.keys, req.GetIdempotencyKey())
	if code != codes.OK {
		return nil, status.Error(code, "failed")
	}
	return &pb.PlaceOrderResponse{}, nil
}

func TestPlaceOrderRetries(t *testing.T) {
	delays, window := orderRetryDelays, orderRetryWindow
	t.Cleanup(func() { orderRetryDelays, orderRetryWindow = delays, window })
	orderRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	orderRetryWindow = 200 * time.Millisecond
	log := logrus.New()
	log.SetOutput(io.Discard)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	for name, tc := range map[string]struct {
		ctx      context.Context
		key      string
		results  []codes.Code
		delay    time.Duration
		want     codes.Code
		attempts int
	}{
		"success":           {key: "k", results: []codes.Code{codes.OK}, want: codes.OK, attempts: 1},
		"recovers":          {key: "k", results: []codes.Code{codes.Unavailable, codes.Unavailable, codes.OK}, want: codes.OK, attempts: 3},
		"gives up":          {key: "k", results: []codes.Code{codes.Unavailable}, want: codes.Unavailable, attempts: 3},
		"rejected card":     {key: "k", results: []codes.Code{codes.InvalidArgument}, want: codes.InvalidArgument, attempts: 1},
		"internal error":    {key: "k", results: []codes.Code{codes.Internal}, want: codes.Internal, attempts: 1},
		"slow failure":      {key: "k", results: []codes.Code{codes.Unavailable}, delay: 250 * time.Millisecond, want: codes.Unavailable, attempts: 1},
		"no key":            {results: []codes.Code{codes.Unavailable}, want: codes.Unavailable, attempts: 1},
		"customer has left": {ctx: canceled, key: "k", results: []codes.Code{codes.Unavailable}, want: codes.Unavailable, attempts: 1},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.ctx == nil {
				tc.ctx = context.Background()
			} else {
				orderRetryDelays = []time.Duration{100 * time.Millisecond}
				defer func() { orderRetryDelays = []time.Duration{time.Millisecond, time.Millisecond} }()
			}
			f := &fakeCheckout{results: tc.results, delay: tc.delay}
			_, err := placeOrder(tc.ctx, log, f, &pb.PlaceOrderRequest{IdempotencyKey: tc.key})
			if status.Code(err) != tc.want {
				t.Errorf("code = %v, want %v", status.Code(err), tc.want)
			}
			if len(f.keys) != tc.attempts {
				t.Errorf("attempts = %d, want %d", len(f.keys), tc.attempts)
			}
			for _, key := range f.keys {
				if key != tc.key {
					t.Errorf("idempotency key = %q, want %q", key, tc.key)
				}
			}
		})
	}
}

func TestIsOrderCanceled(t *testing.T) {
	canceled, err := status.New(codes.InvalidArgument, "canceled").WithDetails(&errdetails.ErrorInfo{Reason: "ORDER_CANCELED"})
	if err != nil {
		t.Fatal(err)
	}
	if !isOrderCanceled(canceled.Err()) {
		t.Error("canceled order was not recognized")
	}
	if isOrderCanceled(status.Error(codes.InvalidArgument, "declined")) {
		t.Error("rejected card was taken for a canceled order")
	}
}
