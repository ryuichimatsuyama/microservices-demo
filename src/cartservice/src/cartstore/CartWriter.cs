using System;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;
using Microsoft.Extensions.Caching.Distributed;
using StackExchange.Redis;

namespace cartservice.cartstore
{
    public interface ICartWriter
    {
        // カートがpreviousのままなら書き換えてtrueを返す。previousがnullなら、カートがないときだけ作る。
        // 読んだ後に別の追加が入っていたらfalseを返し、何も書かない
        Task<bool> TryReplaceAsync(string userId, byte[] previous, byte[] next, TimeSpan expiration);
    }

    public class RedisCartWriter : ICartWriter
    {
        // 項目の名前と値は、読み出しに使うRedisCacheの形式に合わせる
        private const string Script = @"
local current = redis.call('HGET', KEYS[1], 'data')
if ARGV[1] == '0' then
  if current then return 0 end
elseif current ~= ARGV[2] then
  return 0
end
redis.call('HSET', KEYS[1], 'absexp', '-1', 'sldexp', ARGV[4], 'data', ARGV[3])
redis.call('EXPIRE', KEYS[1], ARGV[5])
return 1";

        private readonly Func<Task<IConnectionMultiplexer>> _redis;
        private readonly string _prefix;

        public RedisCartWriter(Func<Task<IConnectionMultiplexer>> redis, string prefix)
        {
            _redis = redis;
            _prefix = prefix;
        }

        public async Task<bool> TryReplaceAsync(string userId, byte[] previous, byte[] next, TimeSpan expiration)
        {
            var db = (await _redis()).GetDatabase();
            var result = await db.ScriptEvaluateAsync(Script, new RedisKey[] { _prefix + userId }, new RedisValue[]
            {
                previous == null ? "0" : "1", previous ?? Array.Empty<byte>(), next, expiration.Ticks, (long)expiration.TotalSeconds,
            });
            return (long)result == 1;
        }
    }

    // Redisを使わないとき用。1つのプロセスの中だけで守る
    public class CacheCartWriter : ICartWriter
    {
        private readonly IDistributedCache _cache;
        private readonly SemaphoreSlim _lock = new(1, 1);

        public CacheCartWriter(IDistributedCache cache) => _cache = cache;

        public async Task<bool> TryReplaceAsync(string userId, byte[] previous, byte[] next, TimeSpan expiration)
        {
            await _lock.WaitAsync();
            try
            {
                var current = await _cache.GetAsync(userId);
                if (previous == null ? current != null : current == null || !current.SequenceEqual(previous))
                {
                    return false;
                }
                await _cache.SetAsync(userId, next, new DistributedCacheEntryOptions { SlidingExpiration = expiration });
                return true;
            }
            finally
            {
                _lock.Release();
            }
        }
    }
}
