using System;
using Datadog.CustomActions;
using FluentAssertions;
using Xunit;

namespace CustomActions.Tests
{
    /// <summary>
    /// Proxy URLs built from the legacy PROXY_* properties must match what the MSI wrote before
    /// setup became the only YAML writer.
    /// </summary>
    public class LegacyMsiOptionsTests
    {
        [Theory]
        [InlineData(null, "1234", "user", "password")]
        [InlineData("", "1234", "user", "password")]
        public void No_Host_Means_No_Proxy(string host, string port, string user, string password)
        {
            LegacyMsiOptions.BuildProxyUrl(host, port, user, password).Should().BeNull();
        }

        [Theory]
        [InlineData("proxy.foo.com", null, null, null, "http://proxy.foo.com:80/")]
        [InlineData("proxy.foo.com", "1234", "puser", "ppass", "http://puser:ppass@proxy.foo.com:1234/")]
        [InlineData("https://Proxy.Foo.Com", "8443", "puser", "ppass", "https://puser:ppass@proxy.foo.com:8443/")]
        [InlineData("proxy.foo.com", "1234", null, "ignored", "http://proxy.foo.com:1234/")]
        [InlineData("proxy.foo.com", null, "puser", null, "http://puser@proxy.foo.com:80/")]
        public void Proxy_Url_Matches_Legacy_Behavior(string host, string port, string user, string password, string expected)
        {
            LegacyMsiOptions.BuildProxyUrl(host, port, user, password).Should().Be(expected);
        }

        [Theory]
        [InlineData("abc")]
        [InlineData("99999")]
        public void Invalid_Port_Is_Rejected(string port)
        {
            Action build = () => LegacyMsiOptions.BuildProxyUrl("proxy.foo.com", port, null, null);

            build.Should().Throw<ArgumentException>();
        }

        [Fact]
        public void Invalid_Host_Is_Rejected_Without_Echoing_It()
        {
            Action build = () => LegacyMsiOptions.BuildProxyUrl("http://user:secret@bad host", null, null, null);

            build.Should().Throw<ArgumentException>()
                .WithMessage("Invalid PROXY_HOST");
        }

        [Theory]
        [InlineData("yes", "true")]
        [InlineData("On", "true")]
        [InlineData("Y", "true")]
        [InlineData("no", "false")]
        [InlineData("OFF", "false")]
        [InlineData("n", "false")]
        [InlineData("true", "true")]
        [InlineData("0", "0")]
        [InlineData("maybe", "maybe")]
        public void Yaml11_Booleans_Are_Normalized(string value, string expected)
        {
            LegacyMsiOptions.NormalizeBoolean(value).Should().Be(expected);
        }
    }
}
