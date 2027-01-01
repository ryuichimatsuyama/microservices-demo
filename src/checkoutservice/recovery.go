package main

import (
	"context"
	"fmt"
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

	recoveryInterval = 30 * time.Second
	// 決済前に載せてから、または前回の失敗から、次に自動処理するまでの時間。
	// 注文の処理にかかる時間より長くし、処理中の注文に割り込まない
	recoveryDelay = time.Minute
	recoveryBatch = 20
	stuckAfter    = 10 * time.Minute

	// 未完了の注文のキーを、次に自動処理する時刻の順に並べたもの
	pendingKey = "checkout:pending"
	// 確認メールをまだ送れていない注文のキーを、次に送る時刻の順に並べたもの
	mailQueueKey = "checkout:mail:pending"
)

// 処理中のPodが延長し続ける。延長が途絶えたら、そのPodは止まったとみなして別の試行が引き継ぐ。
// frontendが送り直している間 (約6秒) に引き継げる長さにする
var orderLockTTL = 3 * time.Second

// 決済済みの注文を配送できないとき、取り消して返金するまでの時間
var refundAfter = time.Hour

// 配送の取消を確認する時間。配送の再試行と返金の時間を足しても、注文のロックより短くする
const cancelShipmentTimeout = 5 * time.Second

func resultKeyOf(key string) string { return "checkout:idempotency:" + key }
func lockKeyOf(key string) string   { return "checkout:idempotency:lock:" + key }
func draftKeyOf(key string) string  { return "checkout:idempotency:draft:" + key }

// mailKeyOf holds the address until the confirmation is sent.
func mailKeyOf(key string) string { return "checkout:mail:address:" + key }

// canceledKeyOf marks an order that must never be charged or shipped again.
func canceledKeyOf(key string) string { return "checkout:idempotency:canceled:" + key }

// lastOrderKeyOf holds the key of the latest order that the user tried to pay for.
func lastOrderKeyOf(userID string) string { return "checkout:user:last-order:" + userID }

// continuedKeyOf holds the key of the earlier order that this one continues.
func continuedKeyOf(key string) string { return "checkout:idempotency:continues:" + key }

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

var extendLockScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("PEXPIRE", KEYS[1], ARGV[2])
else
	return 0
end
`)

// orderLock is held by the attempt that processes the order.
type orderLock struct {
	client *redis.Client
	key    string
	token  string
	ttl    time.Duration
	stop   chan struct{}
}

var errLockLost = status.Error(codes.Unavailable, "another attempt has taken over the order")

// lockOrder returns nil if another attempt is processing the order.
func (cs *checkoutService) lockOrder(ctx context.Context, key string) (*orderLock, error) {
	l := &orderLock{client: cs.redisClient, key: lockKeyOf(key), token: uuid.NewString(), ttl: orderLockTTL, stop: make(chan struct{})}
	acquired, err := l.client.SetNX(ctx, l.key, l.token, l.ttl).Result()
	if err != nil || !acquired {
		return nil, err
	}
	go l.keep()
	return l, nil
}

// keep extends the lock until it is released or lost.
func (l *orderLock) keep() {
	ticker := time.NewTicker(l.ttl / 3)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), l.ttl/3)
			held, err := extendLockScript.Run(ctx, l.client, []string{l.key}, l.token, l.ttl.Milliseconds()).Int()
			cancel()
			if err != nil {
				log.Warnf("failed to extend idempotency lock key=%q: %v", l.key, err)
			} else if held == 0 {
				log.Warnf("lost idempotency lock key=%q", l.key)
				return
			}
		}
	}
}

func (l *orderLock) release() {
	close(l.stop)
	if err := releaseLockScript.Run(context.Background(), l.client, []string{l.key}, l.token).Err(); err != nil {
		log.Errorf("failed to release idempotency lock key=%q: %v", l.key, err)
	}
}

// update writes only while the lock is held. An attempt that was frozen must not
// overwrite the order of the one that took over.
func (l *orderLock) update(ctx context.Context, write func(redis.Pipeliner) error) error {
	var err error
	// 確認から書き込みまでの間にロックが延長されると、失敗してやり直しになる
	for i := 0; i < 3; i++ {
		err = l.client.Watch(ctx, func(tx *redis.Tx) error {
			token, err := tx.Get(ctx, l.key).Result()
			if err == redis.Nil || (err == nil && token != l.token) {
				return errLockLost
			} else if err != nil {
				return err
			}
			_, err = tx.TxPipelined(ctx, write)
			return err
		}, l.key)
		if err != redis.TxFailedErr {
			return err
		}
	}
	return err
}

// savePending records the order before it is charged, so that it can be
// finished even if the customer never retries.
func (cs *checkoutService) savePending(ctx context.Context, lock *orderLock, key string, order *pb.OrderResult, userID, email string) error {
	encoded, err := encodeProto(order)
	if err != nil {
		return err
	}
	now := time.Now()
	return lock.update(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, draftKeyOf(key), encoded, pendingTTL)
		p.HSet(ctx, pendingInfoKeyOf(key), "user_id", userID, "email", email)
		p.HSetNX(ctx, pendingInfoKeyOf(key), "created", now.Unix())
		p.Expire(ctx, pendingInfoKeyOf(key), pendingTTL)
		if userID != "" {
			p.Set(ctx, lastOrderKeyOf(userID), key, pendingTTL)
		}
		p.ZAdd(ctx, pendingKey, redis.Z{Score: float64(now.Add(recoveryDelay).Unix()), Member: key})
		return nil
	})
}

// keyToProcess returns the key of the unfinished order that the request repeats, or
// else its own key. Reopening the cart page gives the order a new key, but if the
// earlier one was paid, a second order would charge the customer twice.
func (cs *checkoutService) keyToProcess(ctx context.Context, key, userID string) (string, error) {
	if userID == "" {
		return key, nil
	}
	keys, err := cs.redisClient.MGet(ctx, continuedKeyOf(key), lastOrderKeyOf(userID)).Result()
	if err != nil {
		return "", err
	}
	// 前回の押下で引き継いでいれば、注文が完了してカートが空になった後も同じ結果を返す
	if earlier, ok := keys[0].(string); ok {
		return earlier, nil
	}
	last, ok := keys[1].(string)
	if !ok || last == key {
		return key, nil
	}

	if known, err := cs.redisClient.Exists(ctx, resultKeyOf(key), draftKeyOf(key), canceledKeyOf(key)).Result(); err != nil || known > 0 {
		return key, err
	}
	unfinished, err := loadProto(ctx, cs.redisClient, draftKeyOf(last), &pb.OrderResult{})
	if err != nil || unfinished == nil {
		return key, err
	}
	// 返金する注文は引き継がない
	if canceled, err := cs.isCanceled(ctx, last); err != nil || canceled {
		return key, err
	}
	cart, err := cs.getUserCart(ctx, userID)
	if err != nil || !sameItems(cart, cartItemsOf(unfinished)) {
		return key, err
	}
	log.Infof("[PlaceOrder] continuing order_id=%q idempotency_key=%q instead of %q", unfinished.GetOrderId(), last, key)
	return last, cs.redisClient.Set(ctx, continuedKeyOf(key), last, pendingTTL).Err()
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

// discardUnpaid removes the order unless another attempt has taken it over, which
// may have charged it in the meantime.
func discardUnpaid(ctx context.Context, lock *orderLock, key string) error {
	return lock.update(ctx, func(p redis.Pipeliner) error {
		removePending(ctx, p, key)
		return nil
	})
}

// chargeOnce charges the order unless an earlier attempt already did, and
// returns the transaction.
func (cs *checkoutService) chargeOnce(ctx context.Context, key string, order *pb.OrderResult, card *pb.CreditCardInfo) (string, error) {
	txID, err := cs.redisClient.HGet(ctx, pendingInfoKeyOf(key), "transaction_id").Result()
	if err == nil {
		return txID, nil
	}
	if err != redis.Nil {
		return "", err
	}
	// orderIDは試行ごとに変わりうるため、再試行でも変わらないキーを渡して二重決済を防ぐ
	txID, err = cs.chargeCard(ctx, orderTotal(order), card, key)
	if err != nil {
		return "", err
	}
	log.Infof("payment went through (transaction_id: %s)", txID)
	// 失敗しても、次の試行でpaymentserviceの記録から決済済みだと分かる
	if err := cs.redisClient.HSet(ctx, pendingInfoKeyOf(key), "transaction_id", txID).Err(); err != nil {
		log.Warnf("failed to record payment idempotency_key=%q: %v", key, err)
	}
	return txID, nil
}

// shipAndSave completes a paid order.
func (cs *checkoutService) shipAndSave(ctx context.Context, key string, order *pb.OrderResult) (*pb.PlaceOrderResponse, error) {
	var err error
	order.ShippingTrackingId, err = cs.shipOrder(ctx, order.GetShippingAddress(), cartItemsOf(order), key)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "shipping error: %+v", err)
	}
	return cs.saveResult(ctx, key, order)
}

// saveResult marks a shipped order as completed. The confirmation is queued in the
// same transaction, so that it is not lost if this process stops before sending it.
func (cs *checkoutService) saveResult(ctx context.Context, key string, order *pb.OrderResult) (*pb.PlaceOrderResponse, error) {
	response := &pb.PlaceOrderResponse{Order: order}
	encoded, err := encodeProto(response)
	var email string
	if err == nil {
		email, err = cs.redisClient.HGet(ctx, pendingInfoKeyOf(key), "email").Result()
		if err == redis.Nil {
			err = nil
		}
	}
	if err == nil {
		_, err = cs.redisClient.TxPipelined(ctx, func(p redis.Pipeliner) error {
			p.Set(ctx, resultKeyOf(key), encoded, resultTTL)
			if email != "" {
				p.Set(ctx, mailKeyOf(key), email, resultTTL)
				p.ZAdd(ctx, mailQueueKey, redis.Z{Score: float64(time.Now().Add(recoveryDelay).Unix()), Member: key})
			}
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
			// 停止の合図では、処理中の注文を途中で打ち切らない
			cs.recoverPending(context.WithoutCancel(ctx), time.Now())
			cs.recoverMails(context.WithoutCancel(ctx), time.Now())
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

	lock, err := cs.lockOrder(ctx, key)
	if err != nil || lock == nil {
		return err
	}
	defer lock.release()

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
		return discardUnpaid(ctx, lock, key)
	}
	info, err := cs.redisClient.HGetAll(ctx, pendingInfoKeyOf(key)).Result()
	if err != nil {
		return err
	}
	created, _ := strconv.ParseInt(info["created"], 10, 64)
	var age time.Duration
	if created > 0 {
		age = now.Sub(time.Unix(created, 0))
	}
	if age >= stuckAfter {
		log.Errorf("[recovery] order is stuck order_id=%q idempotency_key=%q age=%s paid=%t",
			order.GetOrderId(), key, age.Round(time.Second), info["transaction_id"] != "")
	}

	// 取消を決めた後に止まった場合は、返金だけを続ける
	if canceled, err := cs.isCanceled(ctx, key); err != nil {
		return err
	} else if canceled {
		return cs.cancelOrder(ctx, key, order, info["transaction_id"])
	}

	// カードは保存していない。空のカードで呼ぶと、決済済みなら前回の結果が返り、
	// 決済されていなければ拒否される
	txID, err := cs.chargeOnce(ctx, key, order, &pb.CreditCardInfo{})
	if err != nil {
		if status.Code(err) == codes.InvalidArgument {
			log.Warnf("[recovery] discarding unpaid order_id=%q idempotency_key=%q", order.GetOrderId(), key)
			return discardUnpaid(ctx, lock, key)
		}
		return err
	}
	if _, err := cs.shipAndSave(ctx, key, order); err != nil {
		// 配送できないまま期限を過ぎた。配送後に結果を保存できなかった場合 (Internal) は取り消さない
		if status.Code(err) != codes.Unavailable || age < refundAfter {
			return err
		}
		log.Errorf("[recovery] giving up order_id=%q idempotency_key=%q age=%s: %v", order.GetOrderId(), key, age.Round(time.Second), err)
		// 配送の応答待ちで時間を使い切っていても、取消を確認する
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), cancelShipmentTimeout)
		defer cancel()
		trackingID, err := cs.cancelShipment(ctx, key)
		if err != nil {
			return fmt.Errorf("not refunding order_id=%q until shipping confirms that it was not shipped: %w", order.GetOrderId(), err)
		}
		if trackingID == "" {
			return cs.cancelOrder(ctx, key, order, txID)
		}
		log.Warnf("[recovery] already shipped order_id=%q idempotency_key=%q", order.GetOrderId(), key)
		order.ShippingTrackingId = trackingID
		if _, err := cs.saveResult(ctx, key, order); err != nil {
			return err
		}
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
		cs.sendConfirmationAsync(ctx, key, email, order)
	}
	return nil
}

// cancelShipment returns the tracking ID if the order was shipped after all, for
// example when only the response was lost. Otherwise it will never be shipped.
func (cs *checkoutService) cancelShipment(ctx context.Context, key string) (string, error) {
	// 確認できるまで何日かかっても、決済の記録を失わない
	if _, err := cs.redisClient.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Expire(ctx, pendingInfoKeyOf(key), pendingTTL)
		p.Expire(ctx, draftKeyOf(key), pendingTTL)
		return nil
	}); err != nil {
		return "", err
	}
	resp, err := pb.NewShippingServiceClient(cs.shippingSvcConn).CancelShipment(ctx, &pb.CancelShipmentRequest{IdempotencyKey: key})
	return resp.GetShippedTrackingId(), err
}

func (cs *checkoutService) isCanceled(ctx context.Context, key string) (bool, error) {
	n, err := cs.redisClient.Exists(ctx, canceledKeyOf(key)).Result()
	return n > 0, err
}

// cancelOrder refunds a paid order. If the refund or the notice to the
// customer fails, the order stays pending and recovery retries both, but never
// ships the order.
func (cs *checkoutService) cancelOrder(ctx context.Context, key string, order *pb.OrderResult, txID string) error {
	// 配送の応答待ちで時間を使い切っていても、返金する。2つの上限の合計は注文のロックより短い
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orderCompletionTimeout)
	defer cancel()

	// 返金した注文を後から配送しないよう、返金より先に取消を記録する。
	// 返金できない間に記録が消えないよう、期限も延ばす
	if _, err := cs.redisClient.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, canceledKeyOf(key), order.GetOrderId(), pendingTTL)
		p.HSet(ctx, pendingInfoKeyOf(key), "transaction_id", txID)
		p.Expire(ctx, pendingInfoKeyOf(key), pendingTTL)
		p.Expire(ctx, draftKeyOf(key), pendingTTL)
		return nil
	}); err != nil {
		return err
	}
	refundID, err := cs.refundOnce(ctx, key, order, txID)
	if err != nil {
		return err
	}
	if err := cs.notifyCanceled(ctx, key, order, refundID); err != nil {
		return fmt.Errorf("refunded order_id=%q but could not tell the customer: %w", order.GetOrderId(), err)
	}
	return cs.discardPending(ctx, key)
}

// refundOnce remembers the refund, so that retrying the notice does not refund again.
func (cs *checkoutService) refundOnce(ctx context.Context, key string, order *pb.OrderResult, txID string) (string, error) {
	if refundID, err := cs.redisClient.HGet(ctx, pendingInfoKeyOf(key), "refund_id").Result(); err != redis.Nil {
		return refundID, err
	}
	resp, err := pb.NewPaymentServiceClient(cs.paymentSvcConn).Refund(ctx, &pb.RefundRequest{
		TransactionId:  txID,
		Amount:         orderTotal(order),
		IdempotencyKey: key,
	})
	if err != nil {
		return "", fmt.Errorf("could not refund order_id=%q: %w", order.GetOrderId(), err)
	}
	log.Warnf("[recovery] canceled and refunded order_id=%q idempotency_key=%q refund_id=%q", order.GetOrderId(), key, resp.GetRefundId())
	return resp.GetRefundId(), cs.redisClient.HSet(ctx, pendingInfoKeyOf(key), "refund_id", resp.GetRefundId()).Err()
}

// notifyCanceled tells the customer that the order was canceled and refunded. The
// customer may be told twice if the reply is lost.
func (cs *checkoutService) notifyCanceled(ctx context.Context, key string, order *pb.OrderResult, refundID string) error {
	email, err := cs.redisClient.HGet(ctx, pendingInfoKeyOf(key), "email").Result()
	if err == redis.Nil || err == nil && email == "" {
		log.Warnf("[recovery] no address to tell about canceled order_id=%q", order.GetOrderId())
		return nil
	} else if err != nil {
		return err
	}
	_, err = pb.NewEmailServiceClient(cs.emailSvcConn).SendOrderCancellation(ctx, &pb.SendOrderCancellationRequest{
		Email:    email,
		Order:    order,
		RefundId: refundID,
	})
	if err != nil {
		return err
	}
	log.Infof("[recovery] told the customer about canceled order_id=%q", order.GetOrderId())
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

// sendMail sends the confirmation and takes it off the queue. The customer may get
// it twice if the reply is lost.
func (cs *checkoutService) sendMail(ctx context.Context, key, email string, order *pb.OrderResult) error {
	if err := cs.sendOrderConfirmation(ctx, email, order); err != nil {
		return err
	}
	log.Infof("order confirmation email sent order_id=%q", order.GetOrderId())
	// メールの返事を待つ間に時間を使い切っていても、もう一度送らないように消す
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := cs.dropMail(ctx, key); err != nil {
		log.Warnf("failed to record the sent email idempotency_key=%q: %v", key, err)
	}
	return nil
}

func (cs *checkoutService) dropMail(ctx context.Context, key string) error {
	_, err := cs.redisClient.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Del(ctx, mailKeyOf(key))
		p.ZRem(ctx, mailQueueKey, key)
		return nil
	})
	return err
}

// recoverMails sends the confirmations that could not be sent when the order was
// placed. They are given up when the order result expires.
func (cs *checkoutService) recoverMails(ctx context.Context, now time.Time) {
	keys, err := cs.redisClient.ZRangeByScore(ctx, mailQueueKey, &redis.ZRangeBy{
		Min: "-inf", Max: strconv.FormatInt(now.Unix(), 10), Count: recoveryBatch,
	}).Result()
	if err != nil {
		log.Errorf("[recovery] failed to list unsent emails: %v", err)
		return
	}
	for _, key := range keys {
		if err := cs.recoverMail(ctx, key, now); err != nil {
			log.Warnf("[recovery] email idempotency_key=%q: %v", key, err)
			// メールのサービスが止まっている間は、残りも送れない。注文の復旧を待たせない
			if prepareErrorCode(err) == codes.Unavailable {
				return
			}
		}
	}
}

func (cs *checkoutService) recoverMail(ctx context.Context, key string, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, orderCompletionTimeout)
	defer cancel()

	// 別のPodと同時に送らない
	lock, err := cs.lockOrder(ctx, "mail:"+key)
	if err != nil || lock == nil {
		return err
	}
	defer lock.release()

	// 送れない1通が他をふさがないよう、先に次の時刻へ送る
	if err := cs.redisClient.ZAddXX(ctx, mailQueueKey, redis.Z{Score: float64(now.Add(recoveryDelay).Unix()), Member: key}).Err(); err != nil {
		return err
	}
	email, err := cs.redisClient.Get(ctx, mailKeyOf(key)).Result()
	if err == redis.Nil {
		return cs.dropMail(ctx, key)
	} else if err != nil {
		return err
	}
	done, err := loadProto(ctx, cs.redisClient, resultKeyOf(key), &pb.PlaceOrderResponse{})
	if err != nil {
		return err
	}
	if done == nil {
		log.Errorf("[recovery] giving up the confirmation email idempotency_key=%q", key)
		return cs.dropMail(ctx, key)
	}
	return cs.sendMail(ctx, key, email, done.GetOrder())
}
