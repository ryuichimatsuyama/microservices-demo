package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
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

// checkRefunded asserts that k1 was paid back in full once and never shipped.
func (s *shop) checkRefunded(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.refunded) != 1 || s.refunded["k1"] != 15 || s.charged["k1"] != 15 {
		t.Errorf("charges = %v, refunds = %v, want k1: 15 in both", s.charged, s.refunded)
	}
	if s.shipped != 0 {
		t.Errorf("shipped %d times, want 0", s.shipped)
	}
}

func TestRecoverRefundsOrderThatCannotShip(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	stopAtShipping(t, cs, s)
	s.set(func() { s.failShip = true })

	cs.recoverPending(ctx, time.Now().Add(refundAfter-2*recoveryDelay))
	if len(s.refunded) != 0 || pendingCount(t, cs) != 1 {
		t.Fatal("gave up too early")
	}
	cs.recoverPending(ctx, time.Now().Add(refundAfter+recoveryDelay))
	checkNothingPending(t, cs)

	// Neither recovery nor the customer may revive the refunded order.
	s.set(func() { s.failShip = false })
	cs.recoverPending(ctx, time.Now().Add(2*refundAfter))
	if _, err := cs.PlaceOrder(ctx, placeOrderRequest("k1")); status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", status.Code(err))
	}
	s.checkRefunded(t)
	if len(s.cart) != 1 {
		t.Error("cart was emptied, want it kept for a new order")
	}
	if _, err := cs.PlaceOrder(ctx, placeOrderRequest("k2")); err != nil {
		t.Errorf("new order after the refund: %v", err)
	}
}

func TestRecoverShipsAtTheLastMoment(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	stopAtShipping(t, cs, s)

	cs.recoverPending(ctx, time.Now().Add(2*refundAfter))
	checkNothingPending(t, cs)
	resp, err := cs.PlaceOrder(ctx, placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	s.check(t, resp)
}

// Once canceled, an order must not be shipped even if the refund takes days.
func TestRecoverRetriesRefundWithoutShipping(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	stopAtShipping(t, cs, s)
	s.set(func() { s.failShip = true; s.noRefund = true })
	now := time.Now().Add(refundAfter + recoveryDelay)
	cs.recoverPending(ctx, now)

	s.set(func() { s.failShip = false })
	if _, err := cs.PlaceOrder(ctx, placeOrderRequest("k1")); status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", status.Code(err))
	}
	for range 2 {
		now = now.Add(pendingTTL * 3 / 4)
		s.redis.FastForward(pendingTTL * 3 / 4)
		cs.recoverPending(ctx, now)
	}
	if n := pendingCount(t, cs); n != 1 {
		t.Fatalf("%d orders are pending, want 1", n)
	}

	s.set(func() { s.noRefund = false })
	cs.recoverPending(ctx, now.Add(2*recoveryDelay))
	checkNothingPending(t, cs)
	s.checkRefunded(t)
}

// A shipping service that hangs uses up the time of the attempt.
func TestRecoverRefundsWhenShippingHangs(t *testing.T) {
	cs, s := newShop(t)
	stopAtShipping(t, cs, s)
	defer func(d time.Duration) { orderCompletionTimeout = d }(orderCompletionTimeout)
	orderCompletionTimeout = 500 * time.Millisecond
	s.set(func() { s.hangShip = true })

	cs.recoverPending(context.Background(), time.Now().Add(refundAfter+recoveryDelay))
	checkNothingPending(t, cs)
	s.checkRefunded(t)
}

// failFirstSave makes the first attempt to save the result of k1 fail.
type failFirstSave struct{ failed bool }

func (h *failFirstSave) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (h *failFirstSave) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (h *failFirstSave) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if args := cmd.Args(); !h.failed && len(args) > 1 && args[0] == "set" && args[1] == resultKeyOf("k1") {
				h.failed = true
				return errors.New("redis is down")
			}
		}
		return next(ctx, cmds)
	}
}

// The parcel is on its way, but the result could not be saved.
func TestRecoverDoesNotRefundShippedOrder(t *testing.T) {
	cs, s := newShop(t)
	stopAtShipping(t, cs, s)
	hook := &failFirstSave{}
	cs.redisClient.AddHook(hook)

	cs.recoverPending(context.Background(), time.Now().Add(refundAfter+recoveryDelay))
	if !hook.failed || s.shipped != 1 {
		t.Fatalf("failed=%v shipped=%d, want a shipped order that was not saved", hook.failed, s.shipped)
	}
	if len(s.refunded) != 0 || pendingCount(t, cs) != 1 {
		t.Errorf("refunds=%v pending=%d, want no refund and another attempt", s.refunded, pendingCount(t, cs))
	}
}

func TestRecoverDoesNotShipTwice(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	s.set(func() { s.loseShip = true })
	if _, err := cs.PlaceOrder(ctx, placeOrderRequest("k1")); status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v, want Unavailable", status.Code(err))
	}
	s.set(func() { s.loseShip = false })

	cs.recoverPending(ctx, time.Now().Add(2*recoveryDelay))
	checkNothingPending(t, cs)
	resp, err := cs.PlaceOrder(ctx, placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	s.check(t, resp)
}
