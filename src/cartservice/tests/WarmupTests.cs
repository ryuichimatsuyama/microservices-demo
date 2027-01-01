using System;
using System.Diagnostics;
using System.Linq;
using System.Threading.Tasks;
using cartservice.cartstore;
using Grpc.Health.V1;
using Grpc.Net.Client;
using Hipstershop;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Hosting.Server;
using Microsoft.AspNetCore.Hosting.Server.Features;
using Microsoft.AspNetCore.Server.Kestrel.Core;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.Hosting;
using Xunit;
using Status = Grpc.Health.V1.HealthCheckResponse.Types.ServingStatus;

namespace cartservice.tests
{
    public class WarmupTests
    {
        // 最初の数回だけ応答が遅い、または失敗する保存先
        private class SlowStartStore : ICartStore
        {
            private readonly int _slowCalls;
            private readonly bool _fail;
            public volatile int Reads;

            public SlowStartStore(int slowCalls, bool fail)
            {
                _slowCalls = slowCalls;
                _fail = fail;
            }

            public async Task<Cart> GetCartAsync(string userId)
            {
                Reads++;
                if (Reads <= _slowCalls)
                {
                    await Task.Delay(400);
                    if (_fail) throw new Grpc.Core.RpcException(new Grpc.Core.Status(Grpc.Core.StatusCode.FailedPrecondition, "store is down"));
                }
                return new Cart();
            }

            public Task AddItemAsync(string userId, string productId, int quantity, string idempotencyKey = "") => throw new InvalidOperationException("warmup must not write");
            public Task EmptyCartAsync(string userId) => throw new InvalidOperationException("warmup must not write");
            public bool Ping() => true;
        }

        [Theory]
        [InlineData(false)]
        [InlineData(true)]
        public async Task Readiness_WaitsUntilCartReadsAreFast(bool fail)
        {
            var store = new SlowStartStore(3, fail);
            using var host = await new HostBuilder().ConfigureWebHost(web => web
                .UseKestrel(o => o.Listen(System.Net.IPAddress.Loopback, 0, l => l.Protocols = HttpProtocols.Http2))
                .UseStartup<Startup>()
                .ConfigureServices(s => s.AddSingleton<ICartStore>(store))).StartAsync();
            var address = host.Services.GetRequiredService<IServer>().Features.Get<IServerAddressesFeature>().Addresses.Single();
            using var channel = GrpcChannel.ForAddress(address);
            var health = new Health.HealthClient(channel);

            async Task<Status> Check(string service) => (await health.CheckAsync(new HealthCheckRequest { Service = service })).Status;

            Assert.Equal(Status.NotServing, await Check("readiness"));
            Assert.Equal(Status.Serving, await Check(""));

            var limit = Stopwatch.StartNew();
            while (await Check("readiness") != Status.Serving)
            {
                Assert.True(limit.Elapsed < TimeSpan.FromSeconds(15), "never became ready");
                await Task.Delay(50);
            }
            Assert.True(store.Reads >= 6, $"reads={store.Reads}");
        }
    }
}
