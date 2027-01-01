package main

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/frontend/genproto"
)

type recordingCart struct {
	pb.UnimplementedCartServiceServer
	keys []string
}

func (c *recordingCart) AddItem(_ context.Context, req *pb.AddItemRequest) (*pb.Empty, error) {
	c.keys = append(c.keys, req.GetIdempotencyKey())
	return &pb.Empty{}, nil
}

// 送り直しは区別できないといけないが、お客様が同じ商品をもう一度追加したときは別の追加として扱う
func TestInsertCart_EachAdditionHasItsOwnKey(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cart := &recordingCart{}
	srv := grpc.NewServer()
	pb.RegisterCartServiceServer(srv, cart)
	go srv.Serve(lis)
	defer srv.Stop()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	fe := &frontendServer{cartSvcConn: conn}
	for range 2 {
		if err := fe.insertCart(context.Background(), "user", "p1", 1); err != nil {
			t.Fatal(err)
		}
	}
	if len(cart.keys) != 2 || cart.keys[0] == "" || cart.keys[0] == cart.keys[1] {
		t.Fatalf("keys = %q", cart.keys)
	}
}
