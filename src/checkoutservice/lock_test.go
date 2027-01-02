package main

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func setLockTTL(t *testing.T, d time.Duration) {
	before := orderLockTTL
	orderLockTTL = d
	t.Cleanup(func() { orderLockTTL = before })
}

// The pod stops while it holds the order, and comes back after another one has
// completed it.
func TestPlaceOrderTakesOverFromStoppedPod(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	req := placeOrderRequest("k1")
	stopped, _, err := cs.lockOrder(ctx, "k1")
	if err != nil || stopped == nil {
		t.Fatalf("lock: %v %v", stopped, err)
	}
	close(stopped.stop)
	stale, err := cs.newOrder(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(150*time.Millisecond, func() { s.store.passTime(t, orderLockTTL) })

	resp, err := cs.PlaceOrder(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	s.check(t, resp)

	err = cs.savePending(ctx, stopped, "k1", stale, req.UserId, req.Email)
	if status.Code(err) != codes.Unavailable {
		t.Errorf("late write: %v, want it refused", err)
	}
	checkNothingPending(t, cs)
}

func TestStoppedPodDoesNotDiscardOrderTakenOver(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	stopped, _, err := cs.lockOrder(ctx, "k1")
	if err != nil || stopped == nil {
		t.Fatalf("lock: %v %v", stopped, err)
	}
	close(stopped.stop)
	s.store.passTime(t, orderLockTTL)
	stopAtShipping(t, cs, s) // another attempt charges the order

	if err := discardUnpaid(ctx, stopped, "k1"); err != errLockLost {
		t.Errorf("discard: %v, want it refused", err)
	}
	if n := pendingCount(t, cs); n != 1 {
		t.Errorf("pending orders = %d, want the paid one to remain", n)
	}
}

func TestLockIsKeptWhileProcessing(t *testing.T) {
	setLockTTL(t, 300*time.Millisecond)
	cs, s := newShop(t)
	ctx := context.Background()
	lock, _, err := cs.lockOrder(ctx, "k1")
	if err != nil || lock == nil {
		t.Fatalf("lock: %v %v", lock, err)
	}
	for i := 0; i < 4; i++ {
		s.store.passTime(t, 200*time.Millisecond)
		time.Sleep(250 * time.Millisecond)
	}
	if other, _, err := cs.lockOrder(ctx, "k1"); err != nil || other != nil {
		t.Fatalf("second lock: %v %v, want it refused", other, err)
	}
	lock.release()
	other, _, err := cs.lockOrder(ctx, "k1")
	if err != nil || other == nil {
		t.Fatalf("lock after release: %v %v", other, err)
	}
	other.release()
}

// The pod comes back while the payment is on its way, after another one has
// completed the order. It must not leave a part of the order behind.
func TestStoppedPodDoesNotRecordPaymentLate(t *testing.T) {
	cs, s := newShop(t)
	ctx := context.Background()
	stopped, _, err := cs.lockOrder(ctx, "k1")
	if err != nil || stopped == nil {
		t.Fatalf("lock: %v %v", stopped, err)
	}
	close(stopped.stop)
	s.store.passTime(t, orderLockTTL)
	resp, err := cs.PlaceOrder(ctx, placeOrderRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.orders.setTransaction(ctx, "k1", stopped.token, "late"); err != errLockLost {
		t.Errorf("late payment record: %v, want it refused", err)
	}
	s.check(t, resp)
	checkNothingPending(t, cs)
}
