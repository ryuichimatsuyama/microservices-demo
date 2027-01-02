package main

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/genproto"
)

const (
	recoveryInterval = 30 * time.Second
	// 決済前に載せてから、または前回の失敗から、次に自動処理するまでの時間。
	// 注文の処理にかかる時間より長くし、処理中の注文に割り込まない
	recoveryDelay = time.Minute
	recoveryBatch = 20
	stuckAfter    = 10 * time.Minute
)

// 処理中のPodが延長し続ける。延長が途絶えたら、そのPodは止まったとみなして別の試行が引き継ぐ。
// frontendが送り直している間 (約6秒) に引き継げる長さにする
var orderLockTTL = 3 * time.Second

// 決済済みの注文を配送できないとき、取り消して返金するまでの時間
var refundAfter = time.Hour

// 配送の取消を確認する時間。配送の再試行と返金の時間を足しても、注文のロックより短くする
const cancelShipmentTimeout = 5 * time.Second

// orderLock is held by the attempt that processes the order.
type orderLock struct {
	store orderStore
	key   string
	token string
	ttl   time.Duration
	stop  chan struct{}
	done  bool // 結果の保存と同時に外した
}

var errLockLost = status.Error(codes.Unavailable, "another attempt has taken over the order")

// lockOrder returns nil if another attempt is processing the order, or else the order, too.
func (cs *checkoutService) lockOrder(ctx context.Context, key string) (*orderLock, *orderRecord, error) {
	l := &orderLock{store: cs.orders, key: key, token: uuid.NewString(), ttl: orderLockTTL, stop: make(chan struct{})}
	rec, err := l.store.lock(ctx, l.key, l.token, l.ttl)
	if err != nil || rec == nil {
		return nil, nil, err
	}
	go l.keep()
	return l, rec, nil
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
			held, err := l.store.extend(ctx, l.key, l.token, l.ttl)
			cancel()
			if err != nil {
				log.Warnf("failed to extend idempotency lock key=%q: %v", l.key, err)
			} else if !held {
				log.Warnf("lost idempotency lock key=%q", l.key)
				return
			}
		}
	}
}

func (l *orderLock) release() {
	if l.done {
		return
	}
	close(l.stop)
	ctx, cancel := context.WithTimeout(context.Background(), l.ttl)
	defer cancel()
	if err := l.store.unlock(ctx, l.key, l.token); err != nil {
		log.Errorf("failed to release idempotency lock key=%q: %v", l.key, err)
	}
}

// savePending records the order before it is charged, so that it can be
// finished even if the customer never retries.
func (cs *checkoutService) savePending(ctx context.Context, lock *orderLock, key string, order *pb.OrderResult, userID, email string) error {
	return cs.orders.savePending(ctx, key, lock.token, order, userID, email, time.Now().Add(recoveryDelay))
}

// orderToProcess returns the unfinished order that the request repeats, or else its
// own. Reopening the cart page gives the order a new key, but if the
// earlier one was paid, a second order would charge the customer twice.
func (cs *checkoutService) orderToProcess(ctx context.Context, key, userID string) (string, *orderRecord, error) {
	if userID == "" {
		own, err := cs.orders.get(ctx, key)
		return key, own, err
	}
	own, earlier, last, err := cs.orders.open(ctx, key, userID)
	if err != nil {
		return "", nil, err
	}
	// 前回の押下で引き継いでいれば、注文が完了してカートが空になった後も同じ結果を返す
	if earlier != "" {
		rec, err := cs.orders.get(ctx, earlier)
		return earlier, rec, err
	}
	if last == "" || last == key || own.result != nil || own.draft != nil || own.canceled {
		return key, own, nil
	}
	latest, err := cs.orders.get(ctx, last)
	// 返金する注文は引き継がない
	if err != nil || latest.draft == nil || latest.canceled {
		return key, own, err
	}
	unfinished := latest.draft
	cart, err := cs.getUserCart(ctx, userID)
	if err != nil || !sameItems(cart, cartItemsOf(unfinished)) {
		return key, own, err
	}
	log.Infof("[PlaceOrder] continuing order_id=%q idempotency_key=%q instead of %q", unfinished.GetOrderId(), last, key)
	return last, latest, cs.orders.setContinued(ctx, key, last)
}

// discardUnpaid removes the order unless another attempt has taken it over, which
// may have charged it in the meantime.
func discardUnpaid(ctx context.Context, lock *orderLock, key string) error {
	return lock.store.discard(ctx, key, lock.token)
}

// chargeOnce charges the order unless an earlier attempt already did, in which case
// txID is its transaction. It returns the transaction.
func (cs *checkoutService) chargeOnce(ctx context.Context, key, txID string, order *pb.OrderResult, card *pb.CreditCardInfo) (string, error) {
	if txID != "" {
		return txID, nil
	}
	// orderIDは試行ごとに変わりうるため、再試行でも変わらないキーを渡して二重決済を防ぐ
	txID, err := cs.chargeCard(ctx, orderTotal(order), card, key)
	if err != nil {
		return "", err
	}
	log.Infof("payment went through (transaction_id: %s)", txID)
	return txID, nil
}

// shipAndSave completes a paid order.
func (cs *checkoutService) shipAndSave(ctx context.Context, lock *orderLock, key, txID string, order *pb.OrderResult, email string) (*pb.PlaceOrderResponse, error) {
	var err error
	order.ShippingTrackingId, err = cs.shipOrder(ctx, order.GetShippingAddress(), cartItemsOf(order), key)
	if err != nil {
		// 決済の番号は、ふだんは結果と一緒に保存する。ここで残せなくても、次の試行で
		// paymentserviceの記録から決済済みだと分かる。配送の応答待ちで時間を使い切っていても残す
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if err := lock.store.setTransaction(ctx, key, lock.token, txID); err != nil {
			log.Warnf("failed to record payment idempotency_key=%q: %v", key, err)
		}
		return nil, status.Errorf(codes.Unavailable, "shipping error: %+v", err)
	}
	return cs.saveResult(ctx, lock, key, txID, order, email)
}

// saveResult marks a shipped order as completed. The confirmation is queued in the
// same write, so that it is not lost if this process stops before sending it.
func (cs *checkoutService) saveResult(ctx context.Context, lock *orderLock, key, txID string, order *pb.OrderResult, email string) (*pb.PlaceOrderResponse, error) {
	response := &pb.PlaceOrderResponse{Order: order}
	if err := lock.store.complete(ctx, key, lock.token, txID, response, email, time.Now().Add(recoveryDelay)); err == errLockLost {
		return nil, err
	} else if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to save PlaceOrder response: %v", err)
	}
	close(lock.stop)
	lock.done = true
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
	keys, err := cs.orders.due(ctx, pendingQueue, now, recoveryBatch)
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

	lock, rec, err := cs.lockOrder(ctx, key)
	if err != nil || lock == nil {
		return err
	}
	defer lock.release()

	// 失敗し続ける注文が他の注文をふさがないよう、先に次の時刻へ送る
	if err := cs.orders.postpone(ctx, pendingQueue, key, now.Add(recoveryDelay)); err != nil {
		return err
	}

	// 一覧を読んだ後に、お客様の再試行や別のPodが完了させていることがある
	order := rec.draft
	if rec.result != nil || order == nil {
		return discardUnpaid(ctx, lock, key)
	}
	var age time.Duration
	if !rec.created.IsZero() {
		age = now.Sub(rec.created)
	}
	if age >= stuckAfter {
		log.Errorf("[recovery] order is stuck order_id=%q idempotency_key=%q age=%s paid=%t",
			order.GetOrderId(), key, age.Round(time.Second), rec.transactionID != "")
	}

	// 取消を決めた後に止まった場合は、返金だけを続ける
	if rec.canceled {
		return cs.cancelOrder(ctx, lock, key, rec, rec.transactionID)
	}

	// カードは保存していない。空のカードで呼ぶと、決済済みなら前回の結果が返り、
	// 決済されていなければ拒否される
	txID, err := cs.chargeOnce(ctx, key, rec.transactionID, order, &pb.CreditCardInfo{})
	if err != nil {
		if status.Code(err) == codes.InvalidArgument {
			log.Warnf("[recovery] discarding unpaid order_id=%q idempotency_key=%q", order.GetOrderId(), key)
			return discardUnpaid(ctx, lock, key)
		}
		return err
	}
	if _, err := cs.shipAndSave(ctx, lock, key, txID, order, rec.email); err != nil {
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
			return cs.cancelOrder(ctx, lock, key, rec, txID)
		}
		log.Warnf("[recovery] already shipped order_id=%q idempotency_key=%q", order.GetOrderId(), key)
		order.ShippingTrackingId = trackingID
		if _, err := cs.saveResult(ctx, lock, key, txID, order, rec.email); err != nil {
			return err
		}
	}
	log.Infof("[recovery] completed order_id=%q idempotency_key=%q", order.GetOrderId(), key)

	// 止まっている間にお客様が選び直した商品は消さない
	if userID := rec.userID; userID != "" {
		if cart, err := cs.getUserCart(ctx, userID); err != nil {
			log.Warnf("[recovery] order_id=%q: %v", order.GetOrderId(), err)
		} else if sameItems(cart, cartItemsOf(order)) {
			if err := cs.emptyUserCart(ctx, userID); err != nil {
				log.Warnf("[recovery] order_id=%q: %v", order.GetOrderId(), err)
			}
		}
	}
	if email := rec.email; email != "" {
		cs.sendConfirmationAsync(ctx, key, email, order)
	}
	return nil
}

// cancelShipment returns the tracking ID if the order was shipped after all, for
// example when only the response was lost. Otherwise it will never be shipped.
func (cs *checkoutService) cancelShipment(ctx context.Context, key string) (string, error) {
	// 確認できるまで何日かかっても、決済の記録を失わない
	if err := cs.orders.keep(ctx, key); err != nil {
		return "", err
	}
	resp, err := pb.NewShippingServiceClient(cs.shippingSvcConn).CancelShipment(ctx, &pb.CancelShipmentRequest{IdempotencyKey: key})
	return resp.GetShippedTrackingId(), err
}

// cancelOrder refunds a paid order. If the refund or the notice to the
// customer fails, the order stays pending and recovery retries both, but never
// ships the order.
func (cs *checkoutService) cancelOrder(ctx context.Context, lock *orderLock, key string, rec *orderRecord, txID string) error {
	order := rec.draft
	// 配送の応答待ちで時間を使い切っていても、返金する。2つの上限の合計は注文のロックより短い
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orderCompletionTimeout)
	defer cancel()

	// 返金した注文を後から配送しないよう、返金より先に取消を記録する。
	// 返金できない間に記録が消えないよう、期限も延ばす
	if err := cs.orders.cancel(ctx, key, order.GetOrderId(), txID); err != nil {
		return err
	}
	refundID, err := cs.refundOnce(ctx, key, rec, txID)
	if err != nil {
		return err
	}
	if err := cs.notifyCanceled(ctx, rec, refundID); err != nil {
		return fmt.Errorf("refunded order_id=%q but could not tell the customer: %w", order.GetOrderId(), err)
	}
	return discardUnpaid(ctx, lock, key)
}

// refundOnce remembers the refund, so that retrying the notice does not refund again.
func (cs *checkoutService) refundOnce(ctx context.Context, key string, rec *orderRecord, txID string) (string, error) {
	order := rec.draft
	if rec.refundID != "" {
		return rec.refundID, nil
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
	return resp.GetRefundId(), cs.orders.setRefund(ctx, key, resp.GetRefundId())
}

// notifyCanceled tells the customer that the order was canceled and refunded. The
// customer may be told twice if the reply is lost.
func (cs *checkoutService) notifyCanceled(ctx context.Context, rec *orderRecord, refundID string) error {
	order := rec.draft
	if rec.email == "" {
		log.Warnf("[recovery] no address to tell about canceled order_id=%q", order.GetOrderId())
		return nil
	}
	_, err := pb.NewEmailServiceClient(cs.emailSvcConn).SendOrderCancellation(ctx, &pb.SendOrderCancellationRequest{
		Email:    rec.email,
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
	if err := cs.orders.dropMail(ctx, key); err != nil {
		log.Warnf("failed to record the sent email idempotency_key=%q: %v", key, err)
	}
	return nil
}

// recoverMails sends the confirmations that could not be sent when the order was
// placed. They are given up when the order result expires.
func (cs *checkoutService) recoverMails(ctx context.Context, now time.Time) {
	keys, err := cs.orders.due(ctx, mailQueue, now, recoveryBatch)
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
	lock, _, err := cs.lockOrder(ctx, "mail:"+key)
	if err != nil || lock == nil {
		return err
	}
	defer lock.release()

	// 送れない1通が他をふさがないよう、先に次の時刻へ送る
	if err := cs.orders.postpone(ctx, mailQueue, key, now.Add(recoveryDelay)); err != nil {
		return err
	}
	email, err := cs.orders.unsentMail(ctx, key)
	if err != nil {
		return err
	}
	if email == "" {
		return cs.orders.dropMail(ctx, key)
	}
	rec, err := cs.orders.get(ctx, key)
	if err != nil {
		return err
	}
	if rec.result == nil {
		log.Errorf("[recovery] giving up the confirmation email idempotency_key=%q", key)
		return cs.orders.dropMail(ctx, key)
	}
	return cs.sendMail(ctx, key, email, rec.result.GetOrder())
}
