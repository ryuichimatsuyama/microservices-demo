package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/genproto"
)

// stopAtShipping leaves k1 paid but not shipped.
func stopAtShipping(t *testing.T, cs *checkoutService, s *shop) {
	t.Helper()
	s.set(func() { s.failShip = true })
	if _, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1")); status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v, want Unavailable", status.Code(err))
	}
	s.set(func() { s.failShip = false })
}

func pendingCount(t *testing.T, cs *checkoutService) int64 {
	t.Helper()
	n, err := cs.redisClient.ZCard(context.Background(), pendingKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func checkNothingPending(t *testing.T, cs *checkoutService) {
	t.Helper()
	if n := pendingCount(t, cs); n != 0 {
		t.Errorf("%d orders are pending, want none", n)
	}
	n, err := cs.redisClient.Exists(context.Background(), draftKeyOf("k1"), pendingInfoKeyOf("k1")).Result()
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("customer data of the pending order was not deleted")
	}
}

func TestRecoverCompletesPaidOrder(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	stopAtShipping(t, cs, s)

	cs.recoverPending(ctx, time.Now())
	if s.shipped != 0 {
		t.Fatal("recovered before the delay")
	}
	cs.recoverPending(ctx, time.Now().Add(2*recoveryDelay))
	cs.recoverPending(ctx, time.Now().Add(4*recoveryDelay))
	checkNothingPending(t, cs)
	select {
	case got := <-s.mailed:
		if got != "test@example.com" {
			t.Errorf("mailed %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("no confirmation email")
	}

	resp, err := cs.PlaceOrder(ctx, placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	s.check(t, resp)
}

// The payment went through, but checkoutservice never learned about it.
func TestRecoverFindsUnrecordedPayment(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	stopAtShipping(t, cs, s)
	cs.redisClient.HDel(ctx, pendingInfoKeyOf("k1"), "transaction_id")

	cs.recoverPending(ctx, time.Now().Add(2*recoveryDelay))
	checkNothingPending(t, cs)
	resp, err := cs.PlaceOrder(ctx, placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	s.check(t, resp)
}

// A recorded payment must be enough even if paymentservice has forgotten it.
func TestRecoverKeepsPaidOrderWhenPaymentRecordIsGone(t *testing.T) {
	cs, s := newShop(t)
	stopAtShipping(t, cs, s)
	s.set(func() { s.declined = true })

	cs.recoverPending(context.Background(), time.Now().Add(2*recoveryDelay))
	checkNothingPending(t, cs)
	if s.shipped != 1 {
		t.Errorf("shipped %d times, want 1", s.shipped)
	}
}

func TestRecoverDiscardsUnpaidOrder(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	req := placeOrderRequest("k1")
	order, err := cs.newOrder(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	// checkoutservice stopped right before the charge
	if err := cs.savePending(ctx, "k1", order, req.UserId, req.Email); err != nil {
		t.Fatal(err)
	}

	cs.recoverPending(ctx, time.Now().Add(2*recoveryDelay))
	checkNothingPending(t, cs)
	if len(s.charged) != 0 || s.shipped != 0 || len(s.cart) != 1 {
		t.Errorf("charged=%v shipped=%d cart=%v, want an untouched cart only", s.charged, s.shipped, s.cart)
	}
}

func TestRecoverRetriesUntilShippingIsBack(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	stopAtShipping(t, cs, s)
	s.set(func() { s.failShip = true })

	now := time.Now().Add(2 * recoveryDelay)
	cs.recoverPending(ctx, now)
	if n := pendingCount(t, cs); n != 1 {
		t.Fatalf("%d orders are pending, want 1", n)
	}
	s.set(func() { s.failShip = false })
	cs.recoverPending(ctx, now) // not due yet
	if s.shipped != 0 {
		t.Error("retried without a delay")
	}
	cs.recoverPending(ctx, now.Add(2*recoveryDelay))
	checkNothingPending(t, cs)
	if s.shipped != 1 {
		t.Errorf("shipped %d times, want 1", s.shipped)
	}
}

func TestRecoverKeepsNewCart(t *testing.T) {
	cs, s := newShop(t)
	stopAtShipping(t, cs, s)
	s.set(func() { s.cart = []*pb.CartItem{{ProductId: "p2", Quantity: 1}} })

	cs.recoverPending(context.Background(), time.Now().Add(2*recoveryDelay))
	if s.shipped != 1 || len(s.cart) != 1 {
		t.Errorf("shipped=%d cart=%v, want the new cart to be kept", s.shipped, s.cart)
	}
}

func TestRecoverSkipsOrderBeingProcessed(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	stopAtShipping(t, cs, s)
	release, acquired, err := cs.lockOrder(ctx, "k1")
	if err != nil || !acquired {
		t.Fatalf("lock: %v %v", acquired, err)
	}
	cs.recoverPending(ctx, time.Now().Add(2*recoveryDelay))
	if s.shipped != 0 {
		t.Error("processed an order that another attempt holds")
	}
	release()
	cs.recoverPending(ctx, time.Now().Add(2*recoveryDelay))
	if s.shipped != 1 {
		t.Errorf("shipped %d times, want 1", s.shipped)
	}
}

func TestPlaceOrderLeavesNothingPending(t *testing.T) {
	for _, declined := range []bool{false, true} {
		cs, s := newShop(t)
		s.declined = declined
		if _, err := cs.PlaceOrder(context.Background(), placeOrderRequest("k1")); (err != nil) != declined {
			t.Fatalf("declined=%v: err = %v", declined, err)
		}
		checkNothingPending(t, cs)
	}
}

func TestParseRedisAddr(t *testing.T) {
	plain, err := parseRedisAddr("redis-checkout:6379")
	if err != nil || plain.Addr != "redis-checkout:6379" || plain.TLSConfig != nil {
		t.Errorf("plain address: %+v, %v", plain, err)
	}
	tls, err := parseRedisAddr("rediss://:secret@example.com:6379")
	if err != nil || tls.Addr != "example.com:6379" || tls.Password != "secret" || tls.TLSConfig == nil {
		t.Errorf("TLS URL was not parsed (err: %v)", err)
	}
	if _, err := parseRedisAddr("rediss://:secret@example.com:6379/%zz"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v, want an error without the password", err)
	}
}
