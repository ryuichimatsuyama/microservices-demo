package main

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/genproto"
)

const (
	// 完了した注文の結果を残す期間。paymentserviceの決済記録と同じ長さにする。
	// 結果だけが先に消えると、決済なしで2回目の注文が成立しうる
	resultTTL = 24 * time.Hour
	// 未完了の注文を残す期間
	pendingTTL = 7 * 24 * time.Hour
)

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

// キーを、次に自動処理する時刻の順に並べたもの
func queueKeyOf(q queue) string {
	if q == mailQueue {
		return "checkout:mail:pending"
	}
	return "checkout:pending"
}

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

type redisStore struct{ client *redis.Client }

// parseRedisAddr accepts "host:port", or a URL such as "rediss://:password@host:port"
// for TLS and authentication.
func parseRedisAddr(addr string) (*redis.Options, error) {
	if !strings.Contains(addr, "://") {
		return &redis.Options{Addr: addr}, nil
	}
	opts, err := redis.ParseURL(addr)
	if err != nil {
		// 元のエラーは、パスワードを含むURLを表示することがある
		return nil, errors.New("CHECKOUT_REDIS_ADDR is not a valid Redis URL")
	}
	return opts, nil
}

func newRedisStore(ctx context.Context, addr string) (orderStore, error) {
	opts, err := parseRedisAddr(addr)
	if err != nil {
		return nil, err
	}
	client := redis.NewClient(opts)
	if err := client.Ping(ctx).Err(); err != nil {
		return nil, err
	}
	log.Infof("orders are kept in Redis: %s", opts.Addr)
	return redisStore{client}, nil
}

func (s redisStore) lock(ctx context.Context, key, token string, ttl time.Duration) (*orderRecord, error) {
	acquired, err := s.client.SetNX(ctx, lockKeyOf(key), token, ttl).Result()
	if err != nil || !acquired {
		return nil, err
	}
	return s.get(ctx, key)
}

func (s redisStore) extend(ctx context.Context, key, token string, ttl time.Duration) (bool, error) {
	held, err := extendLockScript.Run(ctx, s.client, []string{lockKeyOf(key)}, token, ttl.Milliseconds()).Int()
	return held != 0, err
}

func (s redisStore) unlock(ctx context.Context, key, token string) error {
	return releaseLockScript.Run(ctx, s.client, []string{lockKeyOf(key)}, token).Err()
}

// whileLocked writes only while the token holds the lock.
func (s redisStore) whileLocked(ctx context.Context, key, token string, write func(redis.Pipeliner) error) error {
	lockKey := lockKeyOf(key)
	var err error
	// 確認から書き込みまでの間にロックが延長されると、失敗してやり直しになる
	for i := 0; i < 3; i++ {
		err = s.client.Watch(ctx, func(tx *redis.Tx) error {
			holder, err := tx.Get(ctx, lockKey).Result()
			if err == redis.Nil || (err == nil && holder != token) {
				return errLockLost
			} else if err != nil {
				return err
			}
			_, err = tx.TxPipelined(ctx, write)
			return err
		}, lockKey)
		if err != redis.TxFailedErr {
			return err
		}
	}
	return err
}

func (s redisStore) get(ctx context.Context, key string) (*orderRecord, error) {
	var values *redis.SliceCmd
	var info *redis.MapStringStringCmd
	if _, err := s.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		values = p.MGet(ctx, resultKeyOf(key), draftKeyOf(key), canceledKeyOf(key))
		info = p.HGetAll(ctx, pendingInfoKeyOf(key))
		return nil
	}); err != nil {
		return nil, err
	}
	result, _ := values.Val()[0].(string)
	draft, _ := values.Val()[1].(string)
	m := info.Val()
	rec := &orderRecord{
		canceled: values.Val()[2] != nil,
		userID:   m["user_id"], email: m["email"],
		transactionID: m["transaction_id"], refundID: m["refund_id"],
	}
	if created, _ := strconv.ParseInt(m["created"], 10, 64); created > 0 {
		rec.created = time.Unix(created, 0)
	}
	var err error
	if rec.result, err = decodeProto(result, &pb.PlaceOrderResponse{}); err != nil {
		return nil, err
	}
	rec.draft, err = decodeProto(draft, &pb.OrderResult{})
	return rec, err
}

func (s redisStore) open(ctx context.Context, key, userID string) (*orderRecord, string, string, error) {
	keys, err := s.client.MGet(ctx, continuedKeyOf(key), lastOrderKeyOf(userID)).Result()
	if err != nil {
		return nil, "", "", err
	}
	continued, _ := keys[0].(string)
	last, _ := keys[1].(string)
	rec, err := s.get(ctx, key)
	return rec, continued, last, err
}

func (s redisStore) setContinued(ctx context.Context, key, earlier string) error {
	return s.client.Set(ctx, continuedKeyOf(key), earlier, pendingTTL).Err()
}

func (s redisStore) savePending(ctx context.Context, key, token string, order *pb.OrderResult, userID, email string, next time.Time) error {
	encoded, err := encodeProto(order)
	if err != nil {
		return err
	}
	return s.whileLocked(ctx, key, token, func(p redis.Pipeliner) error {
		p.Set(ctx, draftKeyOf(key), encoded, pendingTTL)
		p.HSet(ctx, pendingInfoKeyOf(key), "user_id", userID, "email", email)
		p.HSetNX(ctx, pendingInfoKeyOf(key), "created", time.Now().Unix())
		p.Expire(ctx, pendingInfoKeyOf(key), pendingTTL)
		if userID != "" {
			p.Set(ctx, lastOrderKeyOf(userID), key, pendingTTL)
		}
		p.ZAdd(ctx, queueKeyOf(pendingQueue), redis.Z{Score: float64(next.Unix()), Member: key})
		return nil
	})
}

func (s redisStore) setTransaction(ctx context.Context, key, token, transactionID string) error {
	return s.whileLocked(ctx, key, token, func(p redis.Pipeliner) error {
		p.HSet(ctx, pendingInfoKeyOf(key), "transaction_id", transactionID)
		return nil
	})
}

func removePending(ctx context.Context, p redis.Pipeliner, key string) {
	p.Del(ctx, draftKeyOf(key), pendingInfoKeyOf(key))
	p.ZRem(ctx, queueKeyOf(pendingQueue), key)
}

func (s redisStore) complete(ctx context.Context, key, token, _ string, response *pb.PlaceOrderResponse, email string, next time.Time) error {
	encoded, err := encodeProto(response)
	if err != nil {
		return err
	}
	return s.whileLocked(ctx, key, token, func(p redis.Pipeliner) error {
		p.Set(ctx, resultKeyOf(key), encoded, resultTTL)
		if email != "" {
			p.Set(ctx, mailKeyOf(key), email, resultTTL)
			p.ZAdd(ctx, queueKeyOf(mailQueue), redis.Z{Score: float64(next.Unix()), Member: key})
		}
		removePending(ctx, p, key)
		p.Del(ctx, lockKeyOf(key))
		return nil
	})
}

func (s redisStore) discard(ctx context.Context, key, token string) error {
	return s.whileLocked(ctx, key, token, func(p redis.Pipeliner) error {
		removePending(ctx, p, key)
		return nil
	})
}

func (s redisStore) keep(ctx context.Context, key string) error {
	_, err := s.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Expire(ctx, pendingInfoKeyOf(key), pendingTTL)
		p.Expire(ctx, draftKeyOf(key), pendingTTL)
		return nil
	})
	return err
}

func (s redisStore) cancel(ctx context.Context, key, orderID, transactionID string) error {
	_, err := s.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, canceledKeyOf(key), orderID, pendingTTL)
		p.HSet(ctx, pendingInfoKeyOf(key), "transaction_id", transactionID)
		p.Expire(ctx, pendingInfoKeyOf(key), pendingTTL)
		p.Expire(ctx, draftKeyOf(key), pendingTTL)
		return nil
	})
	return err
}

func (s redisStore) setRefund(ctx context.Context, key, refundID string) error {
	return s.client.HSet(ctx, pendingInfoKeyOf(key), "refund_id", refundID).Err()
}

func (s redisStore) due(ctx context.Context, q queue, now time.Time, limit int) ([]string, error) {
	return s.client.ZRangeByScore(ctx, queueKeyOf(q), &redis.ZRangeBy{
		Min: "-inf", Max: strconv.FormatInt(now.Unix(), 10), Count: int64(limit),
	}).Result()
}

func (s redisStore) postpone(ctx context.Context, q queue, key string, next time.Time) error {
	return s.client.ZAddXX(ctx, queueKeyOf(q), redis.Z{Score: float64(next.Unix()), Member: key}).Err()
}

func (s redisStore) unsentMail(ctx context.Context, key string) (string, error) {
	email, err := s.client.Get(ctx, mailKeyOf(key)).Result()
	if err == redis.Nil {
		return "", nil
	}
	return email, err
}

func (s redisStore) dropMail(ctx context.Context, key string) error {
	_, err := s.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Del(ctx, mailKeyOf(key))
		p.ZRem(ctx, queueKeyOf(mailQueue), key)
		return nil
	})
	return err
}
