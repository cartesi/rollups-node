// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package deploy

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestPrtDeployBroadcastReportsUncheckedTable(t *testing.T) {
	app := &model.Application{ConsensusType: model.Consensus_PRT}
	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&output)
	// Neither a block hash nor a client exists on the broadcast-only path.
	require.NoError(t, checkPRTDeploymentTable(t.Context(), cmd, nil, app, nil, false))
	require.Contains(t, output.String(), uncheckedPRTTable)
	require.Nil(t, app.PRTRootLog2Step)
}

func TestPrtDeployWithoutRegistrationReportsReceiptTable(t *testing.T) {
	for _, test := range []struct {
		name string
		step uint64
		err  error
		want string
	}{
		{"supported", 30, nil, "Root log2step: 30"},
		{"outside class", 0, ethutil.ErrUnsupportedPRTTournamentTable, "app register will refuse it"},
		{"read failed", 0, errors.New("RPC read failed"), uncheckedPRTTable},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := &model.Application{ConsensusType: model.Consensus_PRT}
			var output bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetErr(&output)
			require.NoError(t, reportPRTDeploymentTable(cmd, app, common.Hash{1}, false, test.step, test.err))
			require.Contains(t, output.String(), test.want)
			require.Nil(t, app.PRTRootLog2Step)
		})
	}
}

// receiptTableCaller accepts only calls pinned to the deployment receipt hash.
type receiptTableCaller struct {
	bind.ContractCaller
	t                  *testing.T
	consensus, factory common.Address
	block              common.Hash
	childHeight        uint64
	readErr            error
	calls              int
}

func (c *receiptTableCaller) CodeAtHash(context.Context, common.Address, common.Hash) ([]byte, error) {
	c.t.Fatal("unexpected code read after a complete ABI reply")
	return nil, nil
}

func (c *receiptTableCaller) CallContractAtHash(_ context.Context, call ethereum.CallMsg, block common.Hash) ([]byte, error) {
	c.t.Helper()
	require.Equal(c.t, c.block, block)
	c.calls++
	if c.readErr != nil {
		return nil, c.readErr
	}
	require.NotNil(c.t, call.To)
	if *call.To == c.consensus {
		dave, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
		require.NoError(c.t, err)
		getter := dave.Methods["getTournamentFactory"]
		require.Equal(c.t, getter.ID, call.Data)
		return getter.Outputs.Pack(c.factory)
	}
	require.Equal(c.t, c.factory, *call.To)
	factory, err := imultileveltournamentfactory.IMultiLevelTournamentFactoryMetaData.GetAbi()
	require.NoError(c.t, err)
	method, err := factory.MethodById(call.Data[:4])
	require.NoError(c.t, err)
	if method.Name == "tournamentLevelCount" {
		return method.Outputs.Pack(uint64(2))
	}
	require.Equal(c.t, "tournamentParameters", method.Name)
	argument, err := method.Inputs.Unpack(call.Data[4:])
	require.NoError(c.t, err)
	step, height := uint64(30), uint64(62)
	if argument[0].(uint64) == 1 {
		step, height = 0, c.childHeight
	}
	return method.Outputs.Pack(imultileveltournamentfactory.TournamentParameters{
		Levels: 2, Log2step: step, Height: height,
	})
}

func TestPrtDeployChecksTableAtReceiptBeforeRegistration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		height   uint64
		register bool
		readErr  error
	}{
		{name: "registered", height: 30, register: true},
		{name: "registration refused", height: 31, register: true},
		{name: "receipt read failed", readErr: errors.New("receipt block unavailable")},
		{name: "registration needs the table", register: true, readErr: errors.New("receipt block unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &model.Application{ConsensusType: model.Consensus_PRT,
				IApplicationAddress: common.Address{1}, IConsensusAddress: common.Address{2}}
			receipt := &types.Receipt{TxHash: common.Hash{3}, BlockHash: common.Hash{4}}
			caller := &receiptTableCaller{t: t, consensus: app.IConsensusAddress,
				factory: common.Address{5}, block: receipt.BlockHash, childHeight: tc.height, readErr: tc.readErr}
			cmd := &cobra.Command{}
			var output bytes.Buffer
			cmd.SetErr(&output)
			err := checkPRTDeploymentTable(t.Context(), cmd, caller, app, receipt, tc.register)
			if tc.readErr != nil {
				require.Equal(t, 1, caller.calls)
				require.Nil(t, app.PRTRootLog2Step)
				if tc.register {
					require.ErrorContains(t, err, tc.readErr.Error())
					require.ErrorContains(t, err, receipt.TxHash.Hex())
					return
				}
				require.NoError(t, err)
				require.Contains(t, output.String(), uncheckedPRTTable)
				require.Contains(t, output.String(), tc.readErr.Error())
				return
			}
			require.Equal(t, 4, caller.calls)
			if tc.height != 30 {
				require.ErrorIs(t, err, ethutil.ErrUnsupportedPRTTournamentTable)
				for _, detail := range []string{"row 1", app.IApplicationAddress.Hex(), app.IConsensusAddress.Hex(), receipt.TxHash.Hex()} {
					require.ErrorContains(t, err, detail)
				}
				require.Nil(t, app.PRTRootLog2Step)
				return
			}
			require.NoError(t, err)
			require.Equal(t, new(uint64(30)), app.PRTRootLog2Step)
		})
	}
}

// classTableCaller serves one factory table at one block hash.
type classTableCaller struct {
	bind.ContractCaller
	t                  *testing.T
	consensus, factory common.Address
	block              common.Hash
	count              uint64
	rows               [][3]uint64 // levels, log2step, height
}

func (c *classTableCaller) CodeAtHash(context.Context, common.Address, common.Hash) ([]byte, error) {
	c.t.Fatal("unexpected code read after a complete ABI reply")
	return nil, nil
}

func (c *classTableCaller) CallContractAtHash(_ context.Context, call ethereum.CallMsg, block common.Hash) ([]byte, error) {
	c.t.Helper()
	require.Equal(c.t, c.block, block)
	require.NotNil(c.t, call.To)
	if *call.To == c.consensus {
		dave, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
		require.NoError(c.t, err)
		return dave.Methods["getTournamentFactory"].Outputs.Pack(c.factory)
	}
	require.Equal(c.t, c.factory, *call.To)
	factory, err := imultileveltournamentfactory.IMultiLevelTournamentFactoryMetaData.GetAbi()
	require.NoError(c.t, err)
	method, err := factory.MethodById(call.Data[:4])
	require.NoError(c.t, err)
	if method.Name == "tournamentLevelCount" {
		return method.Outputs.Pack(c.count)
	}
	require.Equal(c.t, "tournamentParameters", method.Name)
	argument, err := method.Inputs.Unpack(call.Data[4:])
	require.NoError(c.t, err)
	level := argument[0].(uint64)
	require.Less(c.t, level, uint64(len(c.rows)), "the factory has no row %d", level)
	row := c.rows[level]
	return method.Outputs.Pack(imultileveltournamentfactory.TournamentParameters{Levels: row[0], Log2step: row[1], Height: row[2]})
}

// The node plays two rows (s, 92 - s), (0, s) with s from 29 to 38. It refuses every other table.
func TestPrtRegistrationTableClass(t *testing.T) {
	two := func(s uint64) [][3]uint64 { return [][3]uint64{{2, s, 92 - s}, {2, 0, s}} }
	for _, tc := range []struct {
		name  string
		count uint64
		rows  [][3]uint64
		want  uint64 // Zero marks a refused table.
	}{
		{"step 29", 2, two(29), 29},
		{"step 38", 2, two(38), 38},
		{"step 28", 2, two(28), 0},
		{"step 39", 2, two(39), 0},
		{"one level", 1, [][3]uint64{{1, 38, 54}}, 0},
		{"three levels", 3, [][3]uint64{{3, 38, 54}, {3, 20, 18}, {3, 0, 20}}, 0},
		{"row level count differs", 2, [][3]uint64{{2, 38, 54}, {3, 0, 38}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := &classTableCaller{t: t, consensus: common.Address{2}, factory: common.Address{5},
				block: common.Hash{4}, count: tc.count, rows: tc.rows}
			step, err := ethutil.ReadPRTRootLog2Step(t.Context(), caller, caller.consensus, caller.block)
			if tc.want == 0 {
				require.ErrorIs(t, err, ethutil.ErrUnsupportedPRTTournamentTable)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, step)
		})
	}
}
