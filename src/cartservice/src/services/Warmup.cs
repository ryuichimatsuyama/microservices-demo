using System;
using System.Diagnostics;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;
using Grpc.Net.Client;
using Hipstershop;
using Microsoft.AspNetCore.Hosting.Server;
using Microsoft.AspNetCore.Hosting.Server.Features;
using Microsoft.Extensions.Hosting;

namespace cartservice.services
{
    // 起動直後は、Redisへの接続と初回のコンパイルのため応答が遅い。
    // 自分でカートを読み、速く応答できるようになってから準備完了にする
    public class Warmup : BackgroundService
    {
        private static readonly TimeSpan Fast = TimeSpan.FromMilliseconds(50);
        private static readonly TimeSpan CallTimeout = TimeSpan.FromSeconds(2);
        // Redisの障害中でも起動できるように、時間が来たら準備完了にする
        private static readonly TimeSpan GiveUpAfter = TimeSpan.FromSeconds(20);
        private const int RequiredFastCalls = 3;

        private readonly IServer _server;
        private readonly IHostApplicationLifetime _lifetime;
        private volatile bool _done;

        public Warmup(IServer server, IHostApplicationLifetime lifetime)
        {
            _server = server;
            _lifetime = lifetime;
        }

        public bool Done => _done;

        protected override async Task ExecuteAsync(CancellationToken stoppingToken)
        {
            try
            {
                var started = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
                using (_lifetime.ApplicationStarted.Register(() => started.TrySetResult()))
                {
                    await started.Task.WaitAsync(stoppingToken);
                }
                await ReadCartUntilFast(stoppingToken);
            }
            catch (Exception ex) when (!stoppingToken.IsCancellationRequested)
            {
                Console.WriteLine($"Warmup failed: {ex.Message}");
            }
            catch (OperationCanceledException)
            {
                return;
            }
            _done = true;
        }

        private async Task ReadCartUntilFast(CancellationToken stoppingToken)
        {
            var address = _server.Features.Get<IServerAddressesFeature>()?.Addresses.FirstOrDefault();
            if (address == null)
            {
                return; // テスト用のサーバー
            }

            using var channel = GrpcChannel.ForAddress($"http://localhost:{new Uri(address.Replace("*", "localhost").Replace("+", "localhost")).Port}");
            var client = new Hipstershop.CartService.CartServiceClient(channel);
            var total = Stopwatch.StartNew();
            int calls = 0, fast = 0;
            while (fast < RequiredFastCalls && total.Elapsed < GiveUpAfter)
            {
                var one = Stopwatch.StartNew();
                calls++;
                try
                {
                    await client.GetCartAsync(new GetCartRequest { UserId = "warmup" },
                        deadline: DateTime.UtcNow + CallTimeout, cancellationToken: stoppingToken);
                    fast = one.Elapsed < Fast ? fast + 1 : 0;
                }
                catch (Grpc.Core.RpcException) when (!stoppingToken.IsCancellationRequested)
                {
                    fast = 0;
                }
                await Task.Delay(50, stoppingToken);
            }
            Console.WriteLine($"Warmup finished: calls={calls} elapsed={total.ElapsedMilliseconds}ms fast={fast >= RequiredFastCalls}");
        }
    }
}
