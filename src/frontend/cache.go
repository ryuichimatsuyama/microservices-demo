// Copyright 2018 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"sync"
	"time"
)

const (
	// 商品と為替はほとんど変わらない。画面の表示が遅れて変わるのは、この時間まで。
	// 注文の金額は、checkoutserviceが毎回計算するので影響しない
	cacheTTL = 30 * time.Second
	// 相手が止まっている間、古い内容で画面を出し続ける時間
	cacheMaxStale = 5 * time.Minute
	// 利用者が送る値もキーになるので、数に上限を設ける
	cacheMaxEntries = 10000
)

type cacheEntry[V any] struct {
	value     V
	loadedAt  time.Time
	refreshAt time.Time
}

// ttlCacheは、ほかのサービスの返事を短い間だけ覚える。返す値は共有なので、書き換えてはいけない。
type ttlCache[K comparable, V any] struct {
	mu      sync.Mutex
	entries map[K]cacheEntry[V]
	now     func() time.Time
}

func newTTLCache[K comparable, V any]() *ttlCache[K, V] {
	return &ttlCache[K, V]{entries: map[K]cacheEntry[V]{}, now: time.Now}
}

func (c *ttlCache[K, V]) get(ctx context.Context, key K, load func(context.Context) (V, error)) (V, error) {
	c.mu.Lock()
	now := c.now()
	e, ok := c.entries[key]
	ok = ok && now.Sub(e.loadedAt) < cacheMaxStale
	if ok && now.Before(e.refreshAt) {
		c.mu.Unlock()
		return e.value, nil
	}
	if ok {
		// 期限が切れた瞬間に全員が問い合わせないよう、1人だけが取りに行く。失敗したら1秒後にまた試す
		e.refreshAt = now.Add(time.Second)
		c.entries[key] = e
	}
	c.mu.Unlock()

	value, err := load(ctx)
	if err != nil {
		if ok {
			return e.value, nil
		}
		return value, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= cacheMaxEntries {
		clear(c.entries)
	}
	now = c.now()
	c.entries[key] = cacheEntry[V]{value: value, loadedAt: now, refreshAt: now.Add(cacheTTL)}
	return value, nil
}
