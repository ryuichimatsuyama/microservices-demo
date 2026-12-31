package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// checkoutserviceが未完了の注文を持つ期間 (7日、取消のときに延長) より長くする。
	// 先に消えると、取り消した注文を配送しうる
	shipmentTTL = 30 * 24 * time.Hour
	canceled    = "canceled"
)

func shipmentKeyOf(key string) string { return "shipping:shipment:" + key }

// shipments decides once per order whether it is shipped or canceled. Whichever
// comes first is final, so an order is never both shipped and refunded.
type shipments interface {
	// decide records the outcome unless there already is one, and returns the
	// one that holds.
	decide(ctx context.Context, key, outcome string) (string, error)
}

type redisShipments struct{ client *redis.Client }

func (r redisShipments) decide(ctx context.Context, key, outcome string) (string, error) {
	first, err := r.client.SetNX(ctx, shipmentKeyOf(key), outcome, shipmentTTL).Result()
	if err != nil || first {
		return outcome, err
	}
	return r.client.Get(ctx, shipmentKeyOf(key)).Result()
}

// memoryShipments forgets everything on restart. It is only for development.
type memoryShipments struct{ m sync.Map }

func (s *memoryShipments) decide(_ context.Context, key, outcome string) (string, error) {
	v, _ := s.m.LoadOrStore(key, outcome)
	return v.(string), nil
}

// newShipments accepts "host:port", or a URL such as "rediss://:password@host:port".
func newShipments(addr string) (shipments, error) {
	if addr == "" {
		log.Warn("SHIPPING_REDIS_ADDR is not set, shipments are kept in memory")
		return &memoryShipments{}, nil
	}
	opts := &redis.Options{Addr: addr}
	if strings.Contains(addr, "://") {
		var err error
		if opts, err = redis.ParseURL(addr); err != nil {
			// 元のエラーは、パスワードを含むURLを表示することがある
			return nil, errors.New("SHIPPING_REDIS_ADDR is not a valid Redis URL")
		}
	}
	// 呼び出し元の制限時間を守る
	opts.ContextTimeoutEnabled = true
	opts.DialTimeout = time.Second
	opts.ReadTimeout = time.Second
	opts.WriteTimeout = time.Second
	return redisShipments{redis.NewClient(opts)}, nil
}
