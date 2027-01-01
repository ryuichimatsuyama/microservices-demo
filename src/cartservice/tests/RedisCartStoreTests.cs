using System;
using System.Collections.Generic;
using System.Linq;
using System.Net;
using System.Threading;
using System.Threading.Tasks;
using cartservice.cartstore;
using Google.Protobuf;
using Grpc.Core;
using Microsoft.Extensions.Caching.Distributed;
using Microsoft.Extensions.Caching.StackExchangeRedis;
using StackExchange.Redis;
using Xunit;

namespace cartservice.tests
{
    public class RedisCartStoreTests
    {
        private class RecordingCache : IDistributedCache
        {
            public readonly Dictionary<string, byte[]> Values = new();
            public DistributedCacheEntryOptions LastOptions;

            public byte[] Get(string key) => Values.GetValueOrDefault(key);
            public Task<byte[]> GetAsync(string key, CancellationToken token = default) => Task.FromResult(Get(key));
            public void Set(string key, byte[] value, DistributedCacheEntryOptions options) { Values[key] = value; LastOptions = options; }
            public Task SetAsync(string key, byte[] value, DistributedCacheEntryOptions options, CancellationToken token = default) { Set(key, value, options); return Task.CompletedTask; }
            public void Refresh(string key) { }
            public Task RefreshAsync(string key, CancellationToken token = default) => Task.CompletedTask;
            public void Remove(string key) => Values.Remove(key);
            public Task RemoveAsync(string key, CancellationToken token = default) { Remove(key); return Task.CompletedTask; }
        }

        private class Guard : IMemoryGuard
        {
            public bool Room = true;
            public Task<bool> HasRoomAsync() => Task.FromResult(Room);
        }

        private class Clock : TimeProvider
        {
            public DateTimeOffset Now = DateTimeOffset.UnixEpoch.AddYears(50);
            public override DateTimeOffset GetUtcNow() => Now;
        }

        [Fact]
        public async Task Cart_ExpiresWhenUnused_AndIsRemovedWhenEmptied()
        {
            var cache = new RecordingCache();
            var store = new RedisCartStore(cache, new Guard());

            await store.AddItemAsync("user", "1", 2);
            Assert.Equal(TimeSpan.FromDays(7), cache.LastOptions.SlidingExpiration);

            await store.EmptyCartAsync("user");
            Assert.Empty(cache.Values);
            Assert.Empty((await store.GetCartAsync("user")).Items);
        }

        [Fact]
        public async Task NewItems_AreRejectedWithoutRoom_ButCartsCanBeReadAndEmptied()
        {
            var cache = new RecordingCache();
            var guard = new Guard();
            var store = new RedisCartStore(cache, guard);
            await store.AddItemAsync("user", "1", 1);

            guard.Room = false;
            var ex = await Assert.ThrowsAsync<RpcException>(() => store.AddItemAsync("user", "2", 1));
            Assert.Equal(StatusCode.ResourceExhausted, ex.StatusCode);
            Assert.Single((await store.GetCartAsync("user")).Items);
            await store.EmptyCartAsync("user");
            Assert.Empty(cache.Values);
        }

        [Fact]
        public async Task SameKey_AddsOnce_AndKeysStayInternal()
        {
            var cache = new RecordingCache();
            var store = new RedisCartStore(cache, new Guard());

            await store.AddItemAsync("user", "1", 2, "a");
            await store.AddItemAsync("user", "1", 2, "a"); // 送り直し
            Assert.Equal(2, Assert.Single((await store.GetCartAsync("user")).Items).Quantity);

            await store.AddItemAsync("user", "1", 2, "b"); // お客様がもう一度追加した
            await store.AddItemAsync("user", "1", 2, "a"); // 遅れて届いた送り直し
            var cart = await store.GetCartAsync("user");
            Assert.Equal(4, Assert.Single(cart.Items).Quantity);
            Assert.Equal(new Hipstershop.Cart { UserId = "user", Items = { new Hipstershop.CartItem { ProductId = "1", Quantity = 4 } } }.ToByteArray(), cart.ToByteArray());

            // 番号がない呼び出しは、これまでどおり毎回追加する
            await store.AddItemAsync("user", "1", 1);
            await store.AddItemAsync("user", "1", 1);
            Assert.Equal(6, Assert.Single((await store.GetCartAsync("user")).Items).Quantity);
        }

        [Fact]
        public async Task Keys_AreLimited()
        {
            var cache = new RecordingCache();
            var store = new RedisCartStore(cache, new Guard());
            for (var i = 0; i < 12; i++)
            {
                await store.AddItemAsync("user", "1", 1, $"k{i}");
            }
            var stored = Hipstershop.StoredCart.Parser.ParseFrom(cache.Values["user"]);
            Assert.Equal(10, stored.RecentKeys.Count);
            Assert.Equal("k2", stored.RecentKeys[0]);
            Assert.Equal(12, Assert.Single(stored.Items).Quantity);

            var ex = await Assert.ThrowsAsync<RpcException>(() => store.AddItemAsync("user", "1", 1, new string('a', 65)));
            Assert.Equal(StatusCode.InvalidArgument, ex.StatusCode);
        }

        [Fact]
        public async Task Carts_AreCompatibleWithThePreviousVersion()
        {
            var cache = new RecordingCache();
            var store = new RedisCartStore(cache, new Guard());
            cache.Values["user"] = new Hipstershop.Cart { UserId = "user", Items = { new Hipstershop.CartItem { ProductId = "1", Quantity = 1 } } }.ToByteArray();
            await store.AddItemAsync("user", "1", 1, "a");

            // 入れ替えの途中で前の版が書き直しても、番号は残る
            var old = Hipstershop.Cart.Parser.ParseFrom(cache.Values["user"]);
            old.Items[0].Quantity++;
            cache.Values["user"] = old.ToByteArray();

            await store.AddItemAsync("user", "1", 1, "a");
            Assert.Equal(3, Assert.Single((await store.GetCartAsync("user")).Items).Quantity);
        }

        private class SlowWriter : ICartWriter
        {
            public ICartWriter Inner;
            public Func<Task> BeforeFirstWrite;
            public async Task<bool> TryReplaceAsync(string userId, byte[] previous, byte[] next, TimeSpan expiration)
            {
                var before = BeforeFirstWrite;
                BeforeFirstWrite = null;
                if (before != null) await before();
                return await Inner.TryReplaceAsync(userId, previous, next, expiration);
            }
        }

        [Theory]
        [InlineData("a", 1)] // 送り直しが先に済んでいた
        [InlineData("b", 2)] // お客様の別の追加が先に済んでいた
        public async Task LateWrite_DoesNotOverwriteAnotherAddition(string otherKey, int expected)
        {
            var cache = new RecordingCache();
            var inner = new CacheCartWriter(cache);
            var other = new RedisCartStore(cache, new Guard(), inner);
            var late = new RedisCartStore(cache, new Guard(), new SlowWriter
            {
                Inner = inner,
                BeforeFirstWrite = () => other.AddItemAsync("user", "1", 1, otherKey),
            });

            await late.AddItemAsync("user", "1", 1, "a");
            Assert.Equal(expected, Assert.Single((await late.GetCartAsync("user")).Items).Quantity);
        }

        [Fact]
        public async Task AdditionThatTookTooLong_IsNotWritten()
        {
            var cache = new RecordingCache();
            var inner = new CacheCartWriter(cache);
            var other = new RedisCartStore(cache, new Guard(), inner);
            var late = new RedisCartStore(cache, new Guard(), new SlowWriter
            {
                Inner = inner,
                BeforeFirstWrite = async () => { await other.AddItemAsync("user", "1", 1, "b"); await Task.Delay(2100); },
            });

            var ex = await Assert.ThrowsAsync<RpcException>(() => late.AddItemAsync("user", "1", 1, "a"));
            Assert.Equal(StatusCode.Unavailable, ex.StatusCode);
            Assert.Equal(1, Assert.Single((await late.GetCartAsync("user")).Items).Quantity);
        }

        // 本物のRedisが必要。TEST_REDIS_ADDRがなければ何も確かめない
        [Fact]
        public async Task Redis_KeepsEveryConcurrentAddition()
        {
            var address = Environment.GetEnvironmentVariable("TEST_REDIS_ADDR");
            if (string.IsNullOrEmpty(address)) return;
            Task<IConnectionMultiplexer> Connect() => ConnectionMultiplexer.ConnectAsync(RedisConnection.Parse(address)).ContinueWith(t => (IConnectionMultiplexer)t.Result);
            var redis = await Connect();
            var cache = new RedisCache(new RedisCacheOptions { ConnectionMultiplexerFactory = () => Task.FromResult(redis), InstanceName = "cart:" });
            RedisCartStore Store() => new(cache, new Guard(), new RedisCartWriter(() => Task.FromResult(redis), "cart:"));
            var (one, two) = (Store(), Store()); // 2台のPod
            var user = Guid.NewGuid().ToString();

            // 6つの追加を、それぞれ両方のPodに同時に送る
            await Task.WhenAll(Enumerable.Range(0, 6).SelectMany(i => new[] { one.AddItemAsync(user, "1", 1, $"k{i}"), two.AddItemAsync(user, "1", 1, $"k{i}") }));
            Assert.Equal(6, Assert.Single((await one.GetCartAsync(user)).Items).Quantity);

            var ttl = await redis.GetDatabase().KeyTimeToLiveAsync("cart:" + user);
            Assert.InRange(ttl.Value.TotalDays, 6.9, 7);

            // 前の版が書いたカートに足せて、前の版からも読める
            await cache.SetAsync(user, new Hipstershop.Cart { UserId = user, Items = { new Hipstershop.CartItem { ProductId = "1", Quantity = 1 } } }.ToByteArray(), new DistributedCacheEntryOptions { SlidingExpiration = TimeSpan.FromDays(7) });
            await one.AddItemAsync(user, "1", 1, "x");
            Assert.Equal(2, Hipstershop.Cart.Parser.ParseFrom(await cache.GetAsync(user)).Items[0].Quantity);

            await one.EmptyCartAsync(user);
            Assert.Empty((await two.GetCartAsync(user)).Items);
        }

        [Fact]
        public async Task OversizedUserId_IsRejected()
        {
            var cache = new RecordingCache();
            var store = new RedisCartStore(cache, new Guard());
            var ex = await Assert.ThrowsAsync<RpcException>(() => store.AddItemAsync(new string('a', 129), "1", 1));
            Assert.Equal(StatusCode.InvalidArgument, ex.StatusCode);
            Assert.Empty(cache.Values);
        }

        [Fact]
        public async Task MemoryGuard_StopsAtTheLimit_AndRecovers()
        {
            var clock = new Clock();
            var info = "# Memory\r\nused_memory:49\r\nmaxmemory:100\r\n";
            var reads = 0;
            var guard = new RedisMemoryGuard(() => { reads++; return info == null ? throw new Exception("down") : Task.FromResult(info); }, clock);

            Assert.True(await guard.HasRoomAsync());
            info = "used_memory:50\r\nmaxmemory:100\r\n";
            Assert.True(await guard.HasRoomAsync()); // 10秒間は前の結果を使う
            Assert.Equal(1, reads);

            clock.Now += TimeSpan.FromSeconds(10);
            Assert.False(await guard.HasRoomAsync());

            info = null; // 読めない間は、前の判断を続ける
            clock.Now += TimeSpan.FromSeconds(10);
            Assert.False(await guard.HasRoomAsync());

            info = "used_memory:10\r\nmaxmemory:100\r\n";
            clock.Now += TimeSpan.FromSeconds(10);
            Assert.True(await guard.HasRoomAsync());
        }

        [Fact]
        public void MemoryGuard_IgnoresRedisWithoutLimit() =>
            Assert.Equal(0, RedisMemoryGuard.Usage("used_memory:999\r\nmaxmemory:0\r\n"));

        [Fact]
        public void Address_AcceptsUrlAndHostPort()
        {
            var tls = RedisConnection.Parse("rediss://:s3cret@example.test:6380");
            Assert.True(tls.Ssl);
            Assert.Equal("s3cret", tls.Password);
            Assert.True(string.IsNullOrEmpty(tls.User));
            Assert.Equal(new DnsEndPoint("example.test", 6380), Assert.Single(tls.EndPoints));
            Assert.False(tls.AbortOnConnectFail);

            var plain = RedisConnection.Parse("redis-cart:6379");
            Assert.False(plain.Ssl);
            Assert.Single(plain.EndPoints);
            Assert.False(plain.AbortOnConnectFail);
        }

        [Fact]
        public void InvalidAddress_DoesNotLeakThePassword()
        {
            var ex = Assert.Throws<ArgumentException>(() => RedisConnection.Parse("rediss://:s3cret@:bad"));
            Assert.DoesNotContain("s3cret", ex.ToString());
        }
    }
}
