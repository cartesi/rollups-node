// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package config

import (
	"log/slog"
	"net/url"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestResolveServiceLogLevel(t *testing.T) {
	t.Run("returns global level when no override is set", func(t *testing.T) {
		viper.Reset()
		level := ResolveServiceLogLevel(ServiceAdvancer, slog.LevelInfo)
		require.Equal(t, slog.LevelInfo, level)
	})

	t.Run("returns per-service level when override is set", func(t *testing.T) {
		viper.Reset()
		viper.Set(LOG_LEVEL_ADVANCER, "debug")
		level := ResolveServiceLogLevel(ServiceAdvancer, slog.LevelInfo)
		require.Equal(t, slog.LevelDebug, level)
	})

	t.Run("returns global level when override has invalid value", func(t *testing.T) {
		viper.Reset()
		viper.Set(LOG_LEVEL_VALIDATOR, "invalid")
		level := ResolveServiceLogLevel(ServiceValidator, slog.LevelWarn)
		require.Equal(t, slog.LevelWarn, level)
	})

	t.Run("returns global level for unknown service name", func(t *testing.T) {
		viper.Reset()
		level := ResolveServiceLogLevel("unknown-service", slog.LevelError)
		require.Equal(t, slog.LevelError, level)
	})

	t.Run("each service resolves independently", func(t *testing.T) {
		viper.Reset()
		viper.Set(LOG_LEVEL_ADVANCER, "debug")
		viper.Set(LOG_LEVEL_CLAIMER, "error")

		require.Equal(t, slog.LevelDebug, ResolveServiceLogLevel(ServiceAdvancer, slog.LevelInfo))
		require.Equal(t, slog.LevelError, ResolveServiceLogLevel(ServiceClaimer, slog.LevelInfo))
		require.Equal(t, slog.LevelInfo, ResolveServiceLogLevel(ServiceValidator, slog.LevelInfo))
		require.Equal(t, slog.LevelInfo, ResolveServiceLogLevel(ServiceEvmReader, slog.LevelInfo))
		require.Equal(t, slog.LevelInfo, ResolveServiceLogLevel(ServiceJsonrpc, slog.LevelInfo))
		require.Equal(t, slog.LevelInfo, ResolveServiceLogLevel(ServicePrt, slog.LevelInfo))
	})

	t.Run("all service constants are mapped", func(t *testing.T) {
		viper.Reset()
		services := []string{
			ServiceAdvancer, ServiceClaimer, ServiceEvmReader,
			ServiceJsonrpc, ServicePrt, ServiceValidator,
		}
		for _, name := range services {
			_, ok := serviceLogLevelGetters[name]
			require.True(t, ok, "service %q should have a log level getter", name)
		}
	})
}

func TestSafeURL(t *testing.T) {
	t.Run("String redacts full URL", func(t *testing.T) {
		u, _ := url.Parse("https://eth-mainnet.alchemyapi.io/v2/my-secret-key")
		safe := NewSafeURL(u)
		require.Equal(t, "https://eth-mainnet.alchemyapi.io", safe.String())
	})

	t.Run("Raw returns full URL", func(t *testing.T) {
		raw := "https://eth-mainnet.alchemyapi.io/v2/my-secret-key"
		u, _ := url.Parse(raw)
		safe := NewSafeURL(u)
		require.Equal(t, raw, safe.Raw())
	})

	t.Run("String redacts userinfo passwords", func(t *testing.T) {
		u, _ := url.Parse("postgres://user:secret@localhost:5432/mydb")
		safe := NewSafeURL(u)
		require.Equal(t, "postgres://localhost:5432", safe.String())
	})

	t.Run("zero value is safe", func(t *testing.T) {
		var safe SafeURL
		require.Equal(t, "[REDACTED]", safe.String())
		require.Equal(t, "", safe.Raw())
		require.Equal(t, "", safe.Scheme())
		require.Equal(t, "", safe.Host())
	})

	t.Run("nil url is safe", func(t *testing.T) {
		safe := NewSafeURL(nil)
		require.Equal(t, "[REDACTED]", safe.String())
		require.Equal(t, "", safe.Raw())
	})

	t.Run("LogValue returns redacted string", func(t *testing.T) {
		u, _ := url.Parse("https://infura.io/v3/my-api-key")
		safe := NewSafeURL(u)
		logVal := safe.LogValue()
		require.Equal(t, slog.KindString, logVal.Kind())
		require.Equal(t, "https://infura.io", logVal.String())
	})

	t.Run("Scheme and Host delegate correctly", func(t *testing.T) {
		u, _ := url.Parse("wss://example.com:8546/ws")
		safe := NewSafeURL(u)
		require.Equal(t, "wss", safe.Scheme())
		require.Equal(t, "example.com:8546", safe.Host())
	})

	t.Run("ToURLFromString returns SafeURL", func(t *testing.T) {
		safe, err := ToURLFromString("https://host.example/path?key=secret")
		require.NoError(t, err)
		require.Equal(t, "https://host.example", safe.String())
		require.Equal(t, "https://host.example/path?key=secret", safe.Raw())
	})

	t.Run("ToURLFromString error returns zero SafeURL", func(t *testing.T) {
		safe, err := ToURLFromString("://invalid")
		require.Error(t, err)
		require.Equal(t, "[REDACTED]", safe.String())
	})

	t.Run("ToURLFromString rejects ambiguous database URLs", func(t *testing.T) {
		for _, raw := range []string{
			"postgres://user:s3cr#t@db:5432/rollups",
			"postgres://user:s3cret@db:5432/rollups#",
			"postgresql://user:s3cret@db:5432/rollups?sslmode=require&sslmode=disable",
		} {
			safe, err := ToURLFromString(raw)
			require.Error(t, err, raw)
			require.NotContains(t, err.Error(), "s3cr")
			require.Equal(t, "[REDACTED]", safe.String())
		}
	})

	t.Run("ToURLFromString accepts encoded database URLs", func(t *testing.T) {
		safe, err := ToURLFromString("postgres://user:s3cr%23t@db:5432/rollups?sslmode=require&connect_timeout=5")
		require.NoError(t, err)
		require.Equal(t, "postgres://db:5432", safe.String())
	})

	t.Run("ToURLFromString keeps other schemes unchanged", func(t *testing.T) {
		safe, err := ToURLFromString("https://host.example/path?key=a&key=b#fragment")
		require.NoError(t, err)
		require.Equal(t, "https://host.example", safe.String())
	})
}

// The CLI reads an argument that starts with 0x or 0X as an application
// address, so an application name must not start with either prefix. The
// error must give that reason also for 0X, which the lowercase rule refuses
// too. A 0 or an x in another position is permitted.
func TestToApplicationNameFromStringRefusesAnAddressPrefix(t *testing.T) {
	for _, name := range []string{"0x", "0X", "0xabc", "0Xabc"} {
		t.Run("refuses "+name, func(t *testing.T) {
			_, err := ToApplicationNameFromString(name)
			require.ErrorContains(t, err, "must not start with 0x or 0X")
		})
	}
	for _, name := range []string{"x0abc", "a0x", "0", "0abc"} {
		t.Run("accepts "+name, func(t *testing.T) {
			got, err := ToApplicationNameFromString(name)
			require.NoError(t, err)
			require.Equal(t, name, got)
		})
	}
}

func TestEvmReaderReadyMaxStaleness(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	SetDefaults()
	budget, err := GetEvmReaderReadyMaxStaleness()
	require.NoError(t, err)
	require.Zero(t, budget)

	viper.AutomaticEnv()
	t.Setenv(EVM_READER_READY_MAX_STALENESS, "90")
	budget, err = GetEvmReaderReadyMaxStaleness()
	require.NoError(t, err)
	require.Equal(t, 90*time.Second, budget)

	cfg := &NodeConfig{EvmReaderReadyMaxStaleness: budget}
	require.Equal(t, budget, cfg.ToEvmreaderConfig().EvmReaderReadyMaxStaleness)

	t.Setenv(EVM_READER_READY_MAX_STALENESS, "invalid")
	_, err = GetEvmReaderReadyMaxStaleness()
	require.Error(t, err)
}

func TestSentryEnabledIsOptInForNodeAndPRT(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	SetDefaults()
	viper.AutomaticEnv()
	t.Setenv(BLOCKCHAIN_HTTP_ENDPOINT, "http://127.0.0.1:8545")
	t.Setenv(BLOCKCHAIN_ID, "31337")
	t.Setenv(DATABASE_CONNECTION, "postgresql://user:pass@localhost:5432/rollups")

	for _, tc := range []struct {
		name, value string
		enabled     bool
	}{
		{name: "default off"},
		{name: "explicit on", value: "true", enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(FEATURE_SENTRY_ENABLED, tc.value)
			node, err := LoadNodeConfig()
			require.NoError(t, err)
			require.Equal(t, tc.enabled, node.ToPrtConfig().FeatureSentryEnabled)
			prt, err := LoadPrtConfig()
			require.NoError(t, err)
			require.Equal(t, tc.enabled, prt.FeatureSentryEnabled)
		})
	}

	t.Setenv(FEATURE_SENTRY_ENABLED, "invalid")
	_, err := LoadNodeConfig()
	require.ErrorContains(t, err, FEATURE_SENTRY_ENABLED)
	_, err = LoadPrtConfig()
	require.ErrorContains(t, err, FEATURE_SENTRY_ENABLED)
}
