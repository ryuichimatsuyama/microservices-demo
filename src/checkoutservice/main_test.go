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
		CreditCard:     &pb.CreditCardInfo{CreditCardNumber: "4432801561520454"},
		IdempotencyKey: key,
	}
}

// A retried order must reach the payment service with the same key. Otherwise
// the payment service cannot detect the duplicate and charges the card twice.
func TestPlaceOrderRetryReusesPaymentIdempotencyKey(t *testing.T) {
	defer func(d time.Duration) { orderCompletionTimeout = d }(orderCompletionTimeout)
	orderCompletionTimeout = 300 * time.Millisecond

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

// shop keeps state across attempts like the real services: an emptied cart
// stays empty, and a repeated payment key is charged only once.
type shop struct {
	failNotice bool
	notices    []*pb.SendOrderCancellationRequest

	pb.UnimplementedCartServiceServer
	pb.UnimplementedPaymentServiceServer
	pb.UnimplementedShippingServiceServer
	pb.UnimplementedEmailServiceServer

	mu          sync.Mutex
	cart        []*pb.CartItem
	charged     map[string]int64
	refunded    map[string]int64
	shipped     int
	failShip    bool
	loseShip    bool // shipped, but the caller never learns about it
	shippedKeys map[string]bool
	canceled    map[string]bool
	noCancel    bool // shipments cannot be canceled for now
	hangShip    bool
	declined    bool
	noRefund    bool
	mailGate    chan struct{} // emails wait until it is closed
	mailed      chan string
	onCharge    func()
	redis       *miniredis.Miniredis
	cartErr     error // GetCart fails with it once
	mailDown    bool
}

func (s *shop) GetCart(context.Context, *pb.GetCartRequest) (*pb.Cart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.cartErr; err != nil {
		s.cartErr = nil
		return nil, err
	}
	return &pb.Cart{Items: s.cart}, nil
}

func (s *shop) EmptyCart(context.Context, *pb.EmptyCartRequest) (*pb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cart = nil
	return &pb.Empty{}, nil
}

func (s *shop) Charge(_ context.Context, r *pb.ChargeRequest) (*pb.ChargeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, paidBefore := s.charged[r.GetIdempotencyKey()]
	if s.declined || (!paidBefore && r.GetCreditCard().GetCreditCardNumber() == "") {
		return nil, status.Error(codes.InvalidArgument, "declined")
	}
	if _, ok := s.charged[r.GetIdempotencyKey()]; !ok {
		s.charged[r.GetIdempotencyKey()] = r.GetAmount().GetUnits()
	}
	if s.onCharge != nil {
		s.onCharge()
	}
	return &pb.ChargeResponse{TransactionId: "tx"}, nil
}

func (s *shop) GetQuote(context.Context, *pb.GetQuoteRequest) (*pb.GetQuoteResponse, error) {
	return &pb.GetQuoteResponse{CostUsd: &pb.Money{CurrencyCode: "USD", Units: 5}}, nil
}

func (s *shop) Refund(_ context.Context, r *pb.RefundRequest) (*pb.RefundResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.noRefund {
		return nil, status.Error(codes.Unavailable, "refunds are down")
	}
	if r.GetTransactionId() != "tx" {
		return nil, status.Error(codes.FailedPrecondition, "unknown transaction")
	}
	s.refunded[r.GetIdempotencyKey()] += r.GetAmount().GetUnits()
	return &pb.RefundResponse{RefundId: "r1"}, nil
}

func (s *shop) ShipOrder(ctx context.Context, r *pb.ShipOrderRequest) (*pb.ShipOrderResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hangShip {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if s.failShip {
		return nil, status.Error(codes.Unavailable, "shipping is down")
	}
	if s.canceled[r.GetIdempotencyKey()] {
		return nil, status.Error(codes.FailedPrecondition, "canceled")
	}
	if key := r.GetIdempotencyKey(); key == "" || !s.shippedKeys[key] {
		s.shipped++
		s.shippedKeys[key] = true
	}
	if s.loseShip {
		return nil, status.Error(codes.Unavailable, "the response was lost")
	}
	return &pb.ShipOrderResponse{TrackingId: "t1"}, nil
}

func (s *shop) CancelShipment(_ context.Context, r *pb.CancelShipmentRequest) (*pb.CancelShipmentResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.noCancel {
		return nil, status.Error(codes.Unavailable, "shipping is down")
	}
	if s.shippedKeys[r.GetIdempotencyKey()] {
		return &pb.CancelShipmentResponse{ShippedTrackingId: "t1"}, nil
	}
	s.canceled[r.GetIdempotencyKey()] = true
	return &pb.CancelShipmentResponse{}, nil
}

func (s *shop) SendOrderConfirmation(ctx context.Context, r *pb.SendOrderConfirmationRequest) (*pb.Empty, error) {
	s.mu.Lock()
	down := s.mailDown
	s.mu.Unlock()
	if down {
		return nil, status.Error(codes.Unavailable, "email down")
	}
	s.mailed <- r.GetEmail()
	select {
	case <-s.mailGate:
	case <-ctx.Done():
	}
	return &pb.Empty{}, nil
}

func (s *shop) SendOrderCancellation(_ context.Context, r *pb.SendOrderCancellationRequest) (*pb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNotice {
		return nil, status.Error(codes.Unavailable, "email down")
	}
	s.notices = append(s.notices, r)
	return &pb.Empty{}, nil
}

func (s *shop) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// check asserts that one order of a 10 USD item with 5 USD shipping was
// charged and shipped exactly once.
func (s *shop) check(t *testing.T, resp *pb.PlaceOrderResponse) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(resp.GetOrder().GetItems()); n != 1 {
		t.Errorf("order has %d items, want 1", n)
	}
	if len(s.charged) != 1 || s.charged["k1"] != 15 {
		t.Errorf("charges = %v, want only k1: 15", s.charged)
	}
	if s.shipped != 1 {
		t.Errorf("shipped %d times, want 1", s.shipped)
	}
	if len(s.refunded) != 0 {
		t.Errorf("refunds = %v, want none", s.refunded)
	}
	if len(s.cart) != 0 {
		t.Error("cart was not emptied")
	}
}

func newShop(t *testing.T) (*checkoutService, *shop) {
	t.Helper()
	s := &shop{
		cart:        []*pb.CartItem{{ProductId: "p1", Quantity: 1}},
		charged:     map[string]int64{},
		refunded:    map[string]int64{},
		shippedKeys: map[string]bool{},
		canceled:    map[string]bool{},
		redis:       miniredis.RunT(t),
		mailGate:    make(chan struct{}),
		mailed:      make(chan string, 10),
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	pb.RegisterCartServiceServer(srv, s)
	pb.RegisterPaymentServiceServer(srv, s)
	pb.RegisterShippingServiceServer(srv, s)
	pb.RegisterEmailServiceServer(srv, s)
	pb.RegisterProductCatalogServiceServer(srv, fakeCatalog{})
	pb.RegisterCurrencyServiceServer(srv, fakeCurrency{})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	t.Cleanup(func() { close(s.mailGate) })
	rdb := redis.NewClient(&redis.Options{Addr: s.redis.Addr()})
	t.Cleanup(func() { rdb.Close() })

	return &checkoutService{
		productCatalogSvcConn: conn, cartSvcConn: conn, currencySvcConn: conn,
		shippingSvcConn: conn, emailSvcConn: conn, paymentSvcConn: conn, redisClient: rdb,
	}, s
}

func TestPlaceOrderDoesNotWaitForEmail(t *testing.T) {
	cs, s := newShop(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	first, err := cs.PlaceOrder(ctx, placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Error("order waited for the email")
	}
	again, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if again.GetOrder().GetOrderId() != first.GetOrder().GetOrderId() {
		t.Error("retry returned a different order")
	}
	s.check(t, again)
}

func TestPlaceOrderFinishesAfterCallerDisconnects(t *testing.T) {
	cs, s := newShop(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.onCharge = cancel // the caller gives up while the card is being charged

	if _, err := cs.PlaceOrder(ctx, placeOrderRequest("k1")); err != nil {
		t.Fatalf("charged but not completed: %v", err)
	}
	resp, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	s.check(t, resp)
}

func TestPlaceOrderResumesAfterShippingFailure(t *testing.T) {
	cs, s := newShop(t)
	s.failShip = true
	if _, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1")); status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v, want Unavailable", status.Code(err))
	}

	// The paid order must not depend on what is in the cart by now.
	s.set(func() { s.failShip = false; s.cart = nil })
	resp, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	s.check(t, resp)
}

func TestPlaceOrderRebuildsOrderAfterDeclinedCard(t *testing.T) {
	cs, s := newShop(t)
	s.declined = true
	if _, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1")); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
	}

	s.set(func() { s.declined = false })
	req := placeOrderRequest("k1")
	req.Address = &pb.Address{City: "Osaka"}
	resp, err := cs.PlaceOrder(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetOrder().GetShippingAddress().GetCity(); got != "Osaka" {
		t.Errorf("city = %q, want the corrected address", got)
	}
	s.check(t, resp)
}

func TestPlaceOrderRejectsEmptyCart(t *testing.T) {
	cs, s := newShop(t)
	s.cart = nil
	if _, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1")); status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", status.Code(err))
	}
	if len(s.charged) != 0 {
		t.Errorf("charges = %v, want none", s.charged)
	}
}

func TestPlaceOrderCanBeRetriedWhenCartIsUnreachable(t *testing.T) {
	for cart, want := range map[codes.Code]codes.Code{
		codes.Unavailable:      codes.Unavailable,
		codes.DeadlineExceeded: codes.Unavailable,
		codes.Internal:         codes.Internal,
	} {
		t.Run(cart.String(), func(t *testing.T) {
			cs, s := newShop(t)
			s.cartErr = status.Error(cart, "cart is down")
			if _, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1")); status.Code(err) != want {
				t.Fatalf("code = %v, want %v", status.Code(err), want)
			}
			if len(s.charged) != 0 {
				t.Errorf("charges = %v, want none before the cart is read", s.charged)
			}

			resp, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1"))
			if err != nil {
				t.Fatalf("second attempt: %v", err)
			}
			s.check(t, resp)
		})
	}
}

func TestPlaceOrderTakesOverAbandonedAttempt(t *testing.T) {
	cs, s := newShop(t)
	release, acquired, err := cs.lockOrder(context.Background(), "k1")
	if err != nil || !acquired {
		t.Fatalf("lock: %v %v", acquired, err)
	}
	time.AfterFunc(150*time.Millisecond, release) // it ends without a result

	start := time.Now()
	resp, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v, want it to continue as soon as the lock is free", d)
	}
	s.check(t, resp)
}

func TestPlaceOrderSimultaneousAttemptsChargeOnce(t *testing.T) {
	cs, s := newShop(t)
	const n = 5
	type result struct {
		resp *pb.PlaceOrderResponse
		err  error
	}
	results := make(chan result, n)
	for i := 0; i < n; i++ {
		go func() {
			resp, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1"))
			results <- result{resp, err}
		}()
	}
	var orderID string
	for i := 0; i < n; i++ {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		id := r.resp.GetOrder().GetOrderId()
		if orderID != "" && id != orderID {
			t.Errorf("order_id = %q, want %q", id, orderID)
		}
		orderID = id
	}
	resp, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	s.check(t, resp)
}
