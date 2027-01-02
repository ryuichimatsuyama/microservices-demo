package main

import (
	"context"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/genproto"
)

// orderRecord is what is known about an order. Fields that are not known are empty.
type orderRecord struct {
	result   *pb.PlaceOrderResponse // 完了した注文
	draft    *pb.OrderResult        // 未完了の注文
	canceled bool

	userID        string
	email         string
	created       time.Time
	transactionID string
	refundID      string
}

// A queue lists the keys of orders by the time at which recovery looks at them next.
type queue string

const (
	pendingQueue queue = "pending" // 未完了の注文
	mailQueue    queue = "mail"    // 確認メールをまだ送れていない注文
)

// orderStore keeps the orders. Operations that take a token fail with errLockLost
// unless it holds the lock, because an attempt that was frozen must not overwrite
// the order of the one that took over.
type orderStore interface {
	// lock returns the order as it is once the lock is held, or nil if another token holds it.
	lock(ctx context.Context, key, token string, ttl time.Duration) (*orderRecord, error)
	// extend returns false if the lock was lost.
	extend(ctx context.Context, key, token string, ttl time.Duration) (bool, error)
	unlock(ctx context.Context, key, token string) error

	get(ctx context.Context, key string) (*orderRecord, error)
	// open returns the order, the key that it continues, and the key of the
	// latest order that the user tried to pay for.
	open(ctx context.Context, key, userID string) (rec *orderRecord, continued, last string, err error)
	setContinued(ctx context.Context, key, earlier string) error

	// savePending records the order before it is charged.
	savePending(ctx context.Context, key, token string, order *pb.OrderResult, userID, email string, next time.Time) error
	setTransaction(ctx context.Context, key, token, transactionID string) error
	// complete replaces the pending order with its result, and releases the lock.
	// If there is an email address, the order is queued for the confirmation in the
	// same write.
	complete(ctx context.Context, key, token, transactionID string, response *pb.PlaceOrderResponse, email string, next time.Time) error
	// discard removes the pending order and the customer data.
	discard(ctx context.Context, key, token string) error

	// keep makes sure that the pending order does not expire soon.
	keep(ctx context.Context, key string) error
	cancel(ctx context.Context, key, orderID, transactionID string) error
	setRefund(ctx context.Context, key, refundID string) error

	due(ctx context.Context, q queue, now time.Time, limit int) ([]string, error)
	// postpone does nothing if the order has left the queue.
	postpone(ctx context.Context, q queue, key string, next time.Time) error
	// unsentMail returns the address, or "" if there is nothing to send.
	unsentMail(ctx context.Context, key string) (string, error)
	dropMail(ctx context.Context, key string) error
}

func encodeProto(msg proto.Message) (string, error) {
	encoded, err := protojson.Marshal(msg)
	return string(encoded), err
}

// decodeProto returns nil if encoded is empty.
func decodeProto[T proto.Message](encoded string, msg T) (T, error) {
	var none T
	if encoded == "" {
		return none, nil
	}
	if err := protojson.Unmarshal([]byte(encoded), msg); err != nil {
		return none, err
	}
	return msg, nil
}
