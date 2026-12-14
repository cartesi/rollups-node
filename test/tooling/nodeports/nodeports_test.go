// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package nodeports

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestBase(t *testing.T) {
	for _, test := range []struct {
		value string
		want  int
	}{
		{value: "", want: DefaultBase},
		{value: "20000", want: 20000},
		{value: "1", want: 1},
		{value: "65523", want: 65523}, // The inspect API is at 65535.
	} {
		t.Setenv(BaseEnv, test.value)
		base, err := Base()
		require.NoError(t, err, test.value)
		require.Equal(t, test.want, base, test.value)
	}
	for _, value := range []string{"0", "-1", "65524", "port", " 20000"} {
		t.Setenv(BaseEnv, value)
		_, err := Base()
		require.EqualError(t, err, BaseEnv+`="`+value+`" must be a port from 1 to 65523`)
	}
}

// Without BaseEnv the test node uses the defaults of the node configuration.
func TestDefaultBaseGivesTheNodeDefaults(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	config.SetDefaults()
	listeners := map[string]int{
		config.NODE_TELEMETRY_ADDRESS:       NodeTelemetry,
		config.EVM_READER_TELEMETRY_ADDRESS: EvmReaderTelemetry,
		config.ADVANCER_TELEMETRY_ADDRESS:   AdvancerTelemetry,
		config.VALIDATOR_TELEMETRY_ADDRESS:  ValidatorTelemetry,
		config.CLAIMER_TELEMETRY_ADDRESS:    ClaimerTelemetry,
		config.JSONRPC_TELEMETRY_ADDRESS:    JSONRPCTelemetry,
		config.PRT_TELEMETRY_ADDRESS:        PrtTelemetry,
		config.JSONRPC_API_ADDRESS:          JSONRPCAPI,
		config.INSPECT_ADDRESS:              InspectAPI,
	}
	require.Len(t, listeners, len(Offsets), "each listener has one configuration default")
	for key, offset := range listeners {
		require.Contains(t, Offsets, offset, key)
		require.Equal(t, viper.GetString(key), Address(DefaultBase, offset), key)
	}
	require.Equal(t, viper.GetString(config.JSONRPC_API_URL), JSONRPCURL(DefaultBase))
	require.Equal(t, viper.GetString(config.INSPECT_URL), InspectURL(DefaultBase))
}
