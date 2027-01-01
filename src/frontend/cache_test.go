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
	"errors"
	"sync"
	"testing"
	"time"
)

func TestTTLCache(t *testing.T) {
	now := time.Unix(0, 0)
	c := newTTLCache[string, int]()
	c.now = func() time.Time { return now }
	calls, fail := 0, false
	get := func() (int, error) {
		return c.get(context.Background(), "k", func(context.Context) (int, error) {
			calls++
			if fail {
				return 0, errors.New("down")
			}
			return calls, nil
		})
	}
	check := func(step string, want, wantCalls int, wantErr bool) {
		t.Helper()
		v, err := get()
		if v != want || calls != wantCalls || (err != nil) != wantErr {
			t.Fatalf("%s: value=%d calls=%d err=%v", step, v, calls, err)
		}
	}

	fail = true
	check("最初の失敗は返す", 0, 1, true)
	fail = false
	check("失敗は覚えない", 2, 2, false)
	check("期限内は問い合わせない", 2, 2, false)
	now = now.Add(cacheTTL)
	check("期限が切れたら取り直す", 3, 3, false)
	now = now.Add(cacheTTL)
	fail = true
	check("止まっている間は古い値を返す", 3, 4, false)
	check("1秒間は問い合わせない", 3, 4, false)
	now = now.Add(time.Second)
	check("1秒後にまた試す", 3, 5, false)
	now = now.Add(cacheMaxStale)
	check("古すぎる値は返さない", 0, 6, true)
}

func TestTTLCacheLimit(t *testing.T) {
	c := newTTLCache[int, int]()
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < cacheMaxEntries+10; i++ {
				if v, err := c.get(context.Background(), i, func(context.Context) (int, error) { return i, nil }); v != i || err != nil {
					t.Errorf("value=%d err=%v", v, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if len(c.entries) > cacheMaxEntries {
		t.Fatalf("entries=%d", len(c.entries))
	}
}
