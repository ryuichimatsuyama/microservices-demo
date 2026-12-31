package main

import (
	"context"
	"net"
	"testing"
	"time"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/genproto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type slowCheckout struct {
	pb.UnimplementedCheckoutServiceServer
	started chan struct{}
	finish  chan struct{}
}

func (s *slowCheckout) PlaceOrder(ctx context.Context, _ *pb.PlaceOrderRequest) (*pb.PlaceOrderResponse, error) {
	s.started <- struct{}{}
	select {
	case <-s.finish:
		return &pb.PlaceOrderResponse{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func startSlowCheckout(t *testing.T, delay, timeout time.Duration) (s *slowCheckout, order func() <-chan error, stop func(), stopped <-chan error) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s = &slowCheckout{started: make(chan struct{}, 4), finish: make(chan struct{})}
	srv := grpc.NewServer()
	pb.RegisterCheckoutServiceServer(srv, s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveUntilStopped(ctx, srv, lis, delay, timeout) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); conn.Close(); srv.Stop() })
	return s, func() <-chan error {
		result := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := pb.NewCheckoutServiceClient(conn).PlaceOrder(ctx, &pb.PlaceOrderRequest{})
			result <- err
		}()
		return result
	}, cancel, done
}

func TestShutdownFinishesOrdersInProgress(t *testing.T) {
	s, order, stop, stopped := startSlowCheckout(t, 600*time.Millisecond, 5*time.Second)
	first := order()
	<-s.started
	stop()
	// An order that arrives before traffic has moved away is still accepted.
	time.Sleep(150 * time.Millisecond)
	second := order()
	select {
	case <-s.started:
	case err := <-second:
		t.Fatalf("order just after the stop signal: %v", err)
	}
	time.Sleep(700 * time.Millisecond)
	select {
	case <-stopped:
		t.Fatal("stopped while orders were in progress")
	default:
	}
	close(s.finish)
	for _, result := range []<-chan error{first, second} {
		if err := <-result; err != nil {
			t.Errorf("order in progress failed: %v", err)
		}
	}
	if err := <-stopped; err != nil {
		t.Errorf("shutdown: %v", err)
	}
}

func TestShutdownDoesNotWaitForever(t *testing.T) {
	s, order, stop, stopped := startSlowCheckout(t, 0, 200*time.Millisecond)
	result := order()
	<-s.started
	stop()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop")
	}
	if err := <-result; status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable", status.Code(err))
	}
}
