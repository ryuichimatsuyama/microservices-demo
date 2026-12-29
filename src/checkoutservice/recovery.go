package main

import (
	"context"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/genproto"
)

const (
	// 完了した注文の結果を残す期間。paymentserviceの決済記録と同じ長さにする。
	// 結果だけが先に消えると、決済なしで2回目の注文が成立しうる
	resultTTL = 24 * time.Hour
	// 未完了の注文を残す期間
	pendingTTL = 7 * 24 * time.Hour

	orderLockTTL = 30 * time.Second

	recoveryInterval = 30 * time.Second
	// 決済前に載せてから、または前回の失敗から、次に自動処理するまでの時間。
	// ロックの期限より長くし、処理中の注文に割り込まない
	recoveryDelay = time.Minute
	recoveryBatch = 20
	stuckAfter    = 10 * time.Minute

	// 未完了の注文のキーを、次に自動処理する時刻の順に並べたもの
	pendingKey = "checkout:pending"
)

func resultKeyOf(key string) string { return "checkout:idempotency:" + key }
func lockKeyOf(key string) string   { return "checkout:idempotency:lock:" + key }
func draftKeyOf(key string) string  { return "checkout:idempotency:draft:" + key }

// pendingInfoKeyOf holds what the draft lacks to finish the order without the
// customer. The card is never stored.
func pendingInfoKeyOf(key string) string { return "checkout:idempotency:pending:" + key }

var releaseLockScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
else
	return 0
end
`)

// lockOrder reports false if another attempt is processing the order.
func (cs *checkoutService) lockOrder(ctx context.Context, key string) (release func(), acquired bool, err error) {
	token := uuid.NewString()
	acquired, err = cs.redisClient.SetNX(ctx, lockKeyOf(key), token, orderLockTTL).Result()
	if err != nil || !acquired {
		return nil, false, err
	}
	return func() {
		if err := releaseLockScript.Run(context.Background(), cs.redisClient, []string{lockKeyOf(key)}, token).Err(); err != nil {
			log.Errorf("failed to release idempotency lock key=%q: %v", key, err)
		}
	}, true, nil
}

// savePending records the order before it is charged, so that it can be
// finished even if the customer never retries.
func (cs *checkoutService) savePending(ctx context.Context, key string, order *pb.OrderResult, userID, email string) error {
	encoded, err := encodeProto(order)
	if err != nil {
		return err
	}
	now := time.Now()
	_, err = cs.redisClient.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, draftKeyOf(key), encoded, pendingTTL)
		p.HSet(ctx, pendingInfoKeyOf(key), "user_id", userID, "email", email)
		p.HSetNX(ctx, pendingInfoKeyOf(key), "created", now.Unix())
		p.Expire(ctx, pendingInfoKeyOf(key), pendingTTL)
		p.ZAdd(ctx, pendingKey, redis.Z{Score: float64(now.Add(recoveryDelay).Unix()), Member: key})
		return nil
	})
	return err
}

func removePending(ctx context.Context, p redis.Pipeliner, key string) {
	p.Del(ctx, draftKeyOf(key), pendingInfoKeyOf(key))
	p.ZRem(ctx, pendingKey, key)
}

func (cs *checkoutService) discardPending(ctx context.Context, key string) error {
	_, err := cs.redisClient.TxPipelined(ctx, func(p redis.Pipeliner) error {
		removePending(ctx, p, key)
		return nil
	})
	return err
}

// chargeOnce charges the order unless an earlier attempt already did.
func (cs *checkoutService) chargeOnce(ctx context.Context, key string, order *pb.OrderResult, card *pb.CreditCardInfo) error {
	paid, err := cs.redisClient.HExists(ctx, pendingInfoKeyOf(key), "transaction_id").Result()
	if err != nil {
		return err
	}
	if paid {
		return nil
	}
	// orderIDは試行ごとに変わりうるため、再試行でも変わらないキーを渡して二重決済を防ぐ
	txID, err := cs.chargeCard(ctx, orderTotal(order), card, key)
	if err != nil {
		return err
	}
	log.Infof("payment went through (transaction_id: %s)", txID)
	// 失敗しても、次の試行でpaymentserviceの記録から決済済みだと分かる
	if err := cs.redisClient.HSet(ctx, pendingInfoKeyOf(key), "transaction_id", txID).Err(); err != nil {
		log.Warnf("failed to record payment idempotency_key=%q: %v", key, err)
	}
	return nil
}

// shipAndSave completes a paid order.
func (cs *checkoutService) shipAndSave(ctx context.Context, key string, order *pb.OrderResult) (*pb.PlaceOrderResponse, error) {
	var err error
	order.ShippingTrackingId, err = cs.shipOrder(ctx, order.GetShippingAddress(), cartItemsOf(order))
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "shipping error: %+v", err)
	}

	response := &pb.PlaceOrderResponse{Order: order}
	encoded, err := encodeProto(response)
	if err == nil {
		_, err = cs.redisClient.TxPipelined(ctx, func(p redis.Pipeliner) error {
			p.Set(ctx, resultKeyOf(key), encoded, resultTTL)
			removePending(ctx, p, key)
			return nil
		})
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to save PlaceOrder response to Redis: %v", err)
	}
	log.Infof("[PlaceOrder] result cached idempotency_key=%q", key)
	return response, nil
}

func (cs *checkoutService) recoverLoop(ctx context.Context) {
	ticker := time.NewTicker(recoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cs.recoverPending(ctx, time.Now())
		}
	}
}

// recoverPending finishes the orders that nobody has completed in time.
func (cs *checkoutService) recoverPending(ctx context.Context, now time.Time) {
	keys, err := cs.redisClient.ZRangeByScore(ctx, pendingKey, &redis.ZRangeBy{
		Min: "-inf", Max: strconv.FormatInt(now.Unix(), 10), Count: recoveryBatch,
	}).Result()
	if err != nil {
		log.Errorf("[recovery] failed to list pending orders: %v", err)
		return
	}
	for _, key := range keys {
		if err := cs.recoverOrder(ctx, key, now); err != nil {
			log.Warnf("[recovery] idempotency_key=%q: %v", key, err)
		}
	}
}

func (cs *checkoutService) recoverOrder(ctx context.Context, key string, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, orderCompletionTimeout)
	defer cancel()

	release, acquired, err := cs.lockOrder(ctx, key)
	if err != nil || !acquired {
		return err
	}
	defer release()

	// 失敗し続ける注文が他の注文をふさがないよう、先に次の時刻へ送る
	if err := cs.redisClient.ZAddXX(ctx, pendingKey, redis.Z{Score: float64(now.Add(recoveryDelay).Unix()), Member: key}).Err(); err != nil {
		return err
	}

	// 一覧を読んだ後に、お客様の再試行や別のPodが完了させていることがある
	if done, err := loadProto(ctx, cs.redisClient, resultKeyOf(key), &pb.PlaceOrderResponse{}); err != nil {
		return err
	} else if done != nil {
		return cs.discardPending(ctx, key)
	}
	order, err := loadProto(ctx, cs.redisClient, draftKeyOf(key), &pb.OrderResult{})
	if err != nil {
		return err
	}
	if order == nil {
		return cs.discardPending(ctx, key)
	}
	info, err := cs.redisClient.HGetAll(ctx, pendingInfoKeyOf(key)).Result()
	if err != nil {
		return err
	}
	created, _ := strconv.ParseInt(info["created"], 10, 64)
	if age := now.Sub(time.Unix(created, 0)); created > 0 && age >= stuckAfter {
		log.Errorf("[recovery] order is stuck order_id=%q idempotency_key=%q age=%s paid=%t",
			order.GetOrderId(), key, age.Round(time.Second), info["transaction_id"] != "")
	}

	// カードは保存していない。空のカードで呼ぶと、決済済みなら前回の結果が返り、
	// 決済されていなければ拒否される
	if err := cs.chargeOnce(ctx, key, order, &pb.CreditCardInfo{}); err != nil {
		if status.Code(err) == codes.InvalidArgument {
			log.Warnf("[recovery] discarding unpaid order_id=%q idempotency_key=%q", order.GetOrderId(), key)
			return cs.discardPending(ctx, key)
		}
		return err
	}
	if _, err := cs.shipAndSave(ctx, key, order); err != nil {
		return err
	}
	log.Infof("[recovery] completed order_id=%q idempotency_key=%q", order.GetOrderId(), key)

	// 止まっている間にお客様が選び直した商品は消さない
	if userID := info["user_id"]; userID != "" {
		if cart, err := cs.getUserCart(ctx, userID); err != nil {
			log.Warnf("[recovery] order_id=%q: %v", order.GetOrderId(), err)
		} else if sameItems(cart, cartItemsOf(order)) {
			if err := cs.emptyUserCart(ctx, userID); err != nil {
				log.Warnf("[recovery] order_id=%q: %v", order.GetOrderId(), err)
			}
		}
	}
	if email := info["email"]; email != "" {
		cs.sendConfirmationAsync(ctx, email, order)
	}
	return nil
}

func sameItems(a, b []*pb.CartItem) bool {
	diff := map[string]int32{}
	for _, it := range a {
		diff[it.GetProductId()] += it.GetQuantity()
	}
	for _, it := range b {
		diff[it.GetProductId()] -= it.GetQuantity()
	}
	for _, n := range diff {
		if n != 0 {
			return false
		}
	}
	return true
}
