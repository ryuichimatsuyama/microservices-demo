using System;
using System.Net;
using StackExchange.Redis;

namespace cartservice.cartstore
{
    public static class RedisConnection
    {
        // "host:port" の形に加えて、Secretに入っている redis:// と rediss:// (TLS) のURLも受け付ける
        public static ConfigurationOptions Parse(string address)
        {
            ConfigurationOptions options;
            if (address.StartsWith("redis://", StringComparison.Ordinal) || address.StartsWith("rediss://", StringComparison.Ordinal))
            {
                if (!Uri.TryCreate(address, UriKind.Absolute, out var uri) || uri.Host == "")
                {
                    // 値にはパスワードが含まれるため、表示しない
                    throw new ArgumentException("REDIS_ADDR is not a valid Redis URL");
                }
                options = new ConfigurationOptions
                {
                    EndPoints = { new DnsEndPoint(uri.Host, uri.Port > 0 ? uri.Port : 6379) },
                    Ssl = uri.Scheme == "rediss",
                };
                var user = uri.UserInfo.Split(':', 2);
                if (user[0] != "")
                {
                    options.User = Uri.UnescapeDataString(user[0]);
                }
                if (user.Length == 2)
                {
                    options.Password = Uri.UnescapeDataString(user[1]);
                }
            }
            else
            {
                options = ConfigurationOptions.Parse(address);
            }

            // 起動時や切り替わりの間につながらなくても、あとでつなぎ直す
            options.AbortOnConnectFail = false;
            return options;
        }
    }
}
