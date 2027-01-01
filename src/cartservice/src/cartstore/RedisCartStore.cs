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

using System;
using System.Diagnostics;
using System.Linq;
using System.Threading.Tasks;
using Grpc.Core;
using Microsoft.Extensions.Caching.Distributed;
using Google.Protobuf;

namespace cartservice.cartstore
{
    public class RedisCartStore : ICartStore
    {
        // この期間使われなかったカートは消える
        private static readonly TimeSpan Expiration = TimeSpan.FromDays(7);
        // IDはブラウザから届くため、長さを制限する。通常はUUIDの36文字
        private const int MaxUserIdLength = 128;
        private const int MaxKeyLength = 64;
        // 送り直しは数秒以内に届くので、直近の分だけ覚えればよい
        private const int RecentKeys = 10;
        // 呼び出し元はこの時間で諦める (helm-chartのresilience)。その後に追加すると、失敗と伝えた商品が入る
        private static readonly TimeSpan GiveUpAfter = TimeSpan.FromSeconds(2);
        private const int MaxConflicts = 10;
        // 覚えた番号は内部用なので、読み出した側には渡さない
        private static readonly Google.Protobuf.MessageParser<Hipstershop.Cart> CartParser =
            Hipstershop.Cart.Parser.WithDiscardUnknownFields(true);

        private readonly IDistributedCache _cache;
        private readonly IMemoryGuard _guard;
        private readonly ICartWriter _writer;

        public RedisCartStore(IDistributedCache cache, IMemoryGuard guard = null, ICartWriter writer = null)
        {
            _cache = cache;
            _guard = guard;
            _writer = writer ?? new CacheCartWriter(cache);
        }

        public async Task AddItemAsync(string userId, string productId, int quantity, string idempotencyKey = "")
        {
            var elapsed = Stopwatch.StartNew();
            Console.WriteLine($"AddItemAsync called with userId={userId}, productId={productId}, quantity={quantity}");

            if (userId.Length > MaxUserIdLength)
            {
                throw new RpcException(new Status(StatusCode.InvalidArgument, "user ID is too long"));
            }
            if (idempotencyKey.Length > MaxKeyLength)
            {
                throw new RpcException(new Status(StatusCode.InvalidArgument, "idempotency key is too long"));
            }
            if (_guard != null && !await _guard.HasRoomAsync())
            {
                throw new RpcException(new Status(StatusCode.ResourceExhausted, "cart storage is full"));
            }

            try
            {
                // 同じカートへの別の追加と重なったら、新しい内容を読み直して足す
                for (var i = 0; i < MaxConflicts && elapsed.Elapsed < GiveUpAfter; i++)
                {
                    var value = await _cache.GetAsync(userId);
                    var cart = value == null
                        ? new Hipstershop.StoredCart { UserId = userId }
                        : Hipstershop.StoredCart.Parser.ParseFrom(value);
                    if (idempotencyKey != "" && cart.RecentKeys.Contains(idempotencyKey))
                    {
                        Console.WriteLine($"AddItemAsync already applied for userId={userId}, productId={productId}");
                        return;
                    }

                    var existingItem = cart.Items.SingleOrDefault(item => item.ProductId == productId);
                    if (existingItem == null)
                    {
                        cart.Items.Add(new Hipstershop.CartItem { ProductId = productId, Quantity = quantity });
                    }
                    else
                    {
                        existingItem.Quantity += quantity;
                    }
                    // 商品と同じ値に入れて一度に書く。別々に書くと、間で止まったときに食い違う
                    if (idempotencyKey != "")
                    {
                        cart.RecentKeys.Add(idempotencyKey);
                        while (cart.RecentKeys.Count > RecentKeys)
                        {
                            cart.RecentKeys.RemoveAt(0);
                        }
                    }

                    if (elapsed.Elapsed < GiveUpAfter && await _writer.TryReplaceAsync(userId, value, cart.ToByteArray(), Expiration))
                    {
                        return;
                    }
                }
            }
            catch (Exception ex)
            {
                throw new RpcException(new Status(StatusCode.FailedPrecondition, $"Can't access cart storage. {ex}"));
            }
            throw new RpcException(new Status(StatusCode.Unavailable, "could not update the cart in time"));
        }

        public async Task EmptyCartAsync(string userId)
        {
            Console.WriteLine($"EmptyCartAsync called with userId={userId}");

            try
            {
                await _cache.RemoveAsync(userId);
            }
            catch (Exception ex)
            {
                throw new RpcException(new Status(StatusCode.FailedPrecondition, $"Can't access cart storage. {ex}"));
            }
        }

        public async Task<Hipstershop.Cart> GetCartAsync(string userId)
        {
            Console.WriteLine($"GetCartAsync called with userId={userId}");

            try
            {
                // Access the cart from the cache
                var value = await _cache.GetAsync(userId);

                if (value != null)
                {
                    return CartParser.ParseFrom(value);
                }

                // We decided to return empty cart in cases when user wasn't in the cache before
                return new Hipstershop.Cart();
            }
            catch (Exception ex)
            {
                throw new RpcException(new Status(StatusCode.FailedPrecondition, $"Can't access cart storage. {ex}"));
            }
        }

        public bool Ping()
        {
            try
            {
                return true;
            }
            catch (Exception)
            {
                return false;
            }
        }
    }
}
