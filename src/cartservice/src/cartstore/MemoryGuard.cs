using System;
using System.Globalization;
using System.Threading.Tasks;

namespace cartservice.cartstore
{
    public interface IMemoryGuard
    {
        // カートを書き込む空きがあるか
        Task<bool> HasRoomAsync();
    }

    // カートは、注文と決済の記録と同じRedisに置くことがある。
    // メモリが埋まると決済の記録も書けなくなるため、その前にカートだけを断る
    public class RedisMemoryGuard : IMemoryGuard
    {
        public const double MaxUsage = 0.5;
        private static readonly TimeSpan CheckEvery = TimeSpan.FromSeconds(10);

        private readonly Func<Task<string>> _readInfo;
        private readonly TimeProvider _time;
        private volatile Result _last = new(true, DateTimeOffset.MinValue);

        private record Result(bool HasRoom, DateTimeOffset At);

        public RedisMemoryGuard(Func<Task<string>> readInfo, TimeProvider time)
        {
            _readInfo = readInfo;
            _time = time;
        }

        public async Task<bool> HasRoomAsync()
        {
            var last = _last;
            var now = _time.GetUtcNow();
            if (now - last.At < CheckEvery)
            {
                return last.HasRoom;
            }

            bool hasRoom;
            try
            {
                hasRoom = Usage(await _readInfo()) < MaxUsage;
            }
            catch (Exception ex)
            {
                // 使用量が分からないだけでは断らない。Redisの障害なら、続く書き込みが失敗する
                Console.WriteLine($"Could not read Redis memory usage: {ex.Message}");
                hasRoom = last.HasRoom;
            }
            if (last.HasRoom && !hasRoom)
            {
                Console.WriteLine($"Redis memory usage is over {MaxUsage:P0}. Rejecting new cart items to keep room for orders and payments");
            }
            _last = new Result(hasRoom, now);
            return hasRoom;
        }

        // 上限が設定されていないRedisでは0を返す
        public static double Usage(string info)
        {
            double used = 0, max = 0;
            foreach (var line in (info ?? "").Split('\n'))
            {
                var field = line.TrimEnd('\r').Split(':', 2);
                if (field.Length != 2) continue;
                if (field[0] == "used_memory") used = double.Parse(field[1], CultureInfo.InvariantCulture);
                if (field[0] == "maxmemory") max = double.Parse(field[1], CultureInfo.InvariantCulture);
            }
            return max > 0 ? used / max : 0;
        }
    }
}
