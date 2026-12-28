package main

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/genproto"
)

type fakeCart struct {
	pb.UnimplementedCartServiceServer
}

func (fakeCart) GetCart(context.Context, *pb.GetCartRequest) (*pb.Cart, error) {
	return &pb.Cart{Items: []*pb.CartItem{{ProductId: "p1", Quantity: 1}}}, nil
}

func (fakeCart) EmptyCart(context.Context, *pb.EmptyCartRequest) (*pb.Empty, error) {
	return &pb.Empty{}, nil
}

type fakeCatalog struct {
	pb.UnimplementedProductCatalogServiceServer
}

func (fakeCatalog) GetProduct(context.Context, *pb.GetProductRequest) (*pb.Product, error) {
	return &pb.Product{Id: "p1", PriceUsd: &pb.Money{CurrencyCode: "USD", Units: 10}}, nil
}

type fakeCurrency struct {
	pb.UnimplementedCurrencyServiceServer
}

func (fakeCurrency) Convert(_ context.Context, r *pb.CurrencyConversionRequest) (*pb.Money, error) {
	return &pb.Money{CurrencyCode: r.ToCode, Units: r.From.Units, Nanos: r.From.Nanos}, nil
}

type fakeShipping struct {
	pb.UnimplementedShippingServiceServer
}

func (fakeShipping) GetQuote(context.Context, *pb.GetQuoteRequest) (*pb.GetQuoteResponse, error) {
	return &pb.GetQuoteResponse{CostUsd: &pb.Money{CurrencyCode: "USD", Units: 5}}, nil
}

func (fakeShipping) ShipOrder(context.Context, *pb.ShipOrderRequest) (*pb.ShipOrderResponse, error) {
	return &pb.ShipOrderResponse{TrackingId: "t1"}, nil
}

type fakeEmail struct {
	pb.UnimplementedEmailServiceServer
}

func (fakeEmail) SendOrderConfirmation(context.Context, *pb.SendOrderConfirmationRequest) (*pb.Empty, error) {
	return &pb.Empty{}, nil
}

// fakePayment receives every charge, but the response to the first one is too
// late for the caller, as with a network delay.
type fakePayment struct {
	pb.UnimplementedPaymentServiceServer

	mu   sync.Mutex
	keys []string
	err  error
}

func (f *fakePayment) Charge(ctx context.Context, r *pb.ChargeRequest) (*pb.ChargeResponse, error) {
	f.mu.Lock()
	f.keys = append(f.keys, r.GetIdempotencyKey())
	first := len(f.keys) == 1
	f.mu.Unlock()

	if f.err != nil {
		return nil, f.err
	}
	if first {
		<-ctx.Done()
	}
	return &pb.ChargeResponse{TransactionId: "tx"}, nil
}

func (f *fakePayment) receivedKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.keys...)
}

func newTestService(t *testing.T, payment *fakePayment) *checkoutService {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	pb.RegisterCartServiceServer(srv, fakeCart{})
	pb.RegisterProductCatalogServiceServer(srv, fakeCatalog{})
	pb.RegisterCurrencyServiceServer(srv, fakeCurrency{})
	pb.RegisterShippingServiceServer(srv, fakeShipping{})
	pb.RegisterEmailServiceServer(srv, fakeEmail{})
	pb.RegisterPaymentServiceServer(srv, payment)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { rdb.Close() })

	return &checkoutService{
		productCatalogSvcConn: conn,
		cartSvcConn:           conn,
		currencySvcConn:       conn,
		shippingSvcConn:       conn,
		emailSvcConn:          conn,
		paymentSvcConn:        conn,
		redisClient:           rdb,
	}
}

func placeOrderRequest(key string) *pb.PlaceOrderRequest {
	return &pb.PlaceOrderRequest{
		UserId:         "u1",
		UserCurrency:   "USD",
		Email:          "test@example.com",
		Address:        &pb.Address{},
		CreditCard:     &pb.CreditCardInfo{},
		IdempotencyKey: key,
	}
}

// A retried order must reach the payment service with the same key. Otherwise
// the payment service cannot detect the duplicate and charges the card twice.
func TestPlaceOrderRetryReusesPaymentIdempotencyKey(t *testing.T) {
	payment := &fakePayment{}
	cs := newTestService(t, payment)
	const key = "order-key-1"

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := cs.PlaceOrder(ctx, placeOrderRequest(key)); err == nil {
		t.Fatal("first attempt: want a timeout, got success")
	}

	if _, err := cs.PlaceOrder(context.Background(), placeOrderRequest(key)); err != nil {
		t.Fatalf("retry: %v", err)
	}

	got := payment.receivedKeys()
	if len(got) != 2 {
		t.Fatalf("payment service received %d charges, want 2", len(got))
	}
	for i, k := range got {
		if k != key {
			t.Errorf("charge %d: idempotency key = %q, want %q", i+1, k, key)
		}
	}
}

func TestPlaceOrderUsesDifferentPaymentKeysForDifferentOrders(t *testing.T) {
	payment := &fakePayment{keys: []string{"earlier"}} // no delayed response
	cs := newTestService(t, payment)

	for _, key := range []string{"order-key-1", "order-key-2"} {
		if _, err := cs.PlaceOrder(context.Background(), placeOrderRequest(key)); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
	}

	got := payment.receivedKeys()[1:]
	if len(got) != 2 || got[0] == got[1] {
		t.Fatalf("payment keys = %q, want two different keys", got)
	}
}

// A rejected card must not look like an outage of the checkout service.
func TestPlaceOrderPaymentErrorCodes(t *testing.T) {
	for _, tc := range []struct{ payment, want codes.Code }{
		{codes.InvalidArgument, codes.InvalidArgument},
		{codes.Unavailable, codes.Internal},
	} {
		t.Run(tc.payment.String(), func(t *testing.T) {
			cs := newTestService(t, &fakePayment{err: status.Error(tc.payment, "payment failed")})
			_, err := cs.PlaceOrder(context.Background(), placeOrderRequest("order-key-1"))
			if got := status.Code(err); got != tc.want {
				t.Errorf("code = %v, want %v (err: %v)", got, tc.want, err)
			}
		})
	}
}
