// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/ethutil"
)

const sentryFixturePageSize = uint64(8)

type sentryDeployOptions struct {
	prefix, dappPath string
	period           uint64
	manager          common.Address
	roster           []common.Address
	extraArgs        []string
}

type sentryTestApp struct {
	name             string
	address          common.Address
	consensusAddress common.Address
	id               int64
	dave             *idaveconsensus.IDaveConsensus
}

func sentryTestSigner(t testing.TB) common.Address {
	t.Helper()
	kind, err := config.GetPrtAuthKind()
	if errors.Is(err, config.ErrNotDefined) {
		// The node applies the mnemonic default at startup.
		kind = config.AuthKindMnemonicVar
	} else {
		require.NoError(t, err)
	}
	require.Contains(t, []config.AuthKind{config.AuthKindMnemonicVar, config.AuthKindMnemonicFile}, kind,
		"the release devnet fixture uses a funded mnemonic PRT signer")
	mnemonic, err := config.GetPrtAuthMnemonic()
	require.NoError(t, err)
	index, err := config.GetPrtAuthMnemonicAccountIndex()
	require.NoError(t, err)
	key, err := ethutil.MnemonicToPrivateKey(mnemonic.Value, index.Value)
	require.NoError(t, err)
	return crypto.PubkeyToAddress(key.PublicKey)
}

func startSentryTestNode(t testing.TB, proxyURL string, enabled bool, overrides ...string) {
	t.Helper()
	if sharedNode != nil {
		stopSharedNode(t)
	}
	env := []string{
		config.FEATURE_SENTRY_ENABLED + "=" + strconv.FormatBool(enabled),
		"CARTESI_LOG_LEVEL_PRT=debug",
		"CARTESI_PRT_POLLING_INTERVAL=1",
	}
	if proxyURL != "" {
		env = append(env, config.BLOCKCHAIN_HTTP_ENDPOINT+"="+proxyURL)
	}
	startSharedNodeWithEnv(t, append(env, overrides...)...)
}

func beginSentryLogCheck(t *testing.T) *LogChecker {
	t.Helper()
	logs := &LogChecker{}
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist)
	t.Cleanup(func() { logs.CheckLogs(t) })
	return logs
}

func sentryTestRepository(ctx context.Context, t testing.TB) repository.Repository {
	t.Helper()
	dsn, err := config.GetDatabaseConnection()
	require.NoError(t, err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	require.NoError(t, err)
	return repo
}

func requireSentryTestPage(ctx context.Context, t testing.TB) {
	t.Helper()
	repo := sentryTestRepository(ctx, t)
	defer repo.Close()
	_, total, err := repo.ListApplications(ctx,
		repository.ApplicationFilter{Enabled: new(true), ConsensusType: new(model.Consensus_PRT)},
		repository.Pagination{Limit: sentryFixturePageSize}, false)
	require.NoError(t, err)
	require.LessOrEqual(t, total, sentryFixturePageSize, "the optional turn requires one complete application page")
}

func deploySentryTestApp(
	ctx context.Context, t testing.TB, client *ethclient.Client, opts sentryDeployOptions,
) sentryTestApp {
	t.Helper()
	requireSentryTestPage(ctx, t)
	app := sentryTestApp{name: uniqueAppName(opts.prefix)}
	roster := make([]string, len(opts.roster))
	for i, address := range opts.roster {
		roster[i] = address.Hex()
	}
	args := []string{
		prtFlag, terminalFixtureSaltFlag, uniqueSalt(), claimStagingPeriodFlag, strconv.FormatUint(opts.period, 10),
		"--sentry-manager", opts.manager.Hex(), "--sentries", strings.Join(roster, ","),
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		repo := sentryTestRepository(cleanup, t)
		record, err := repo.GetApplication(cleanup, app.name)
		repo.Close()
		if errors.Is(err, repository.ErrNotFound) {
			return
		}
		require.NoError(t, err)
		if record != nil && record.Enabled {
			require.NoError(t, disableApplication(cleanup, app.name))
		}
	})
	address, consensus, err := deployApplicationWithConsensus(ctx, app.name, opts.dappPath, append(args, opts.extraArgs...)...)
	require.NoError(t, err)
	app.address, app.consensusAddress = common.HexToAddress(address), common.HexToAddress(consensus)
	app.dave, err = idaveconsensus.NewIDaveConsensus(app.consensusAddress, client)
	require.NoError(t, err)
	head, err := client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	call := &bind.CallOpts{Context: ctx, BlockHash: head.Hash()}
	period, err := app.dave.GetClaimStagingPeriod(call)
	require.NoError(t, err)
	require.Zero(t, period.Cmp(new(big.Int).SetUint64(opts.period)))
	manager, err := app.dave.GetSentryManager(call)
	require.NoError(t, err)
	require.Equal(t, opts.manager, manager)
	count, err := app.dave.GetNumberOfSentries(call)
	require.NoError(t, err)
	require.Zero(t, count.Cmp(big.NewInt(int64(len(opts.roster)))))
	for i, address := range opts.roster {
		slot := big.NewInt(int64(i) + 1)
		got, err := app.dave.GetSentryId(call, address)
		require.NoError(t, err)
		require.Zero(t, got.Cmp(slot))
		member, err := app.dave.GetSentryById(call, slot)
		require.NoError(t, err)
		require.Equal(t, address, member)
	}
	repo := sentryTestRepository(ctx, t)
	defer repo.Close()
	record, err := repo.GetApplication(ctx, app.name)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.Equal(t, app.address, record.IApplicationAddress)
	require.Equal(t, app.consensusAddress, record.IConsensusAddress)
	app.id = record.ID
	requireSentryTestPage(ctx, t)
	return app
}

type sentryTestRoot struct {
	address      common.Address
	epoch        uint64
	view         *itournament.ITournament
	start, close uint64
	initial      common.Hash
}

func prepareOpenSentryRoot(
	ctx context.Context, t testing.TB, client *ethclient.Client, app sentryTestApp, epoch uint64,
) sentryTestRoot {
	t.Helper()
	stored := waitForTournamentAndCommitment(ctx, t, require.New(t), app.name, epoch)
	address, closeBlock := prtProtectionEnd(ctx, t, client, app.consensusAddress, epoch)
	require.Equal(t, stored.Address, address)
	view, err := itournament.NewITournament(address, client)
	require.NoError(t, err)
	head, err := client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	opts := &bind.CallOpts{Context: ctx, BlockHash: head.Hash()}
	descriptor, err := view.TournamentDescriptor(opts)
	require.NoError(t, err)
	require.Less(t, head.Number.Uint64(), closeBlock, "observe the open root before progressing it")
	sealed, err := app.dave.GetCurrentSealedEpoch(opts)
	require.NoError(t, err)
	require.Zero(t, sealed.EpochNumber.Cmp(new(big.Int).SetUint64(epoch)))
	require.Equal(t, address, sealed.Tournament)
	stage, err := app.dave.CanStageTournamentResult(opts)
	require.NoError(t, err)
	require.False(t, stage.IsFinished)
	require.False(t, stage.IsTournamentResultStaged)
	if epoch == 0 {
		require.Zero(t, sealed.InputIndexLowerBound.Sign())
		require.Zero(t, sealed.InputIndexUpperBound.Sign())
	}
	return sentryTestRoot{address: address, epoch: epoch, view: view, start: descriptor.StartInstant,
		close: closeBlock, initial: common.Hash(descriptor.InitialHash)}
}

type sentryTestVote struct {
	receipt *types.Receipt
	tx      *types.Transaction
}

func requireSentryVote(
	ctx context.Context, t testing.TB, client *ethclient.Client, app sentryTestApp,
	epoch uint64, signer common.Address, slot uint64, hash common.Hash, count uint64,
) sentryTestVote {
	t.Helper()
	e, s := new(big.Int).SetUint64(epoch), new(big.Int).SetUint64(slot)
	var event *idaveconsensus.IDaveConsensusSentryClaim
	require.NoError(t, pollUntil(ctx, time.Second, func() (bool, error) {
		events, err := app.dave.FilterSentryClaim(&bind.FilterOpts{Context: ctx}, []*big.Int{e}, []*big.Int{s}, []common.Address{signer})
		if err != nil {
			return false, err
		}
		defer events.Close()
		if events.Next() {
			event = events.Event
			if events.Next() {
				return false, fmt.Errorf("more than one sentry vote for epoch %d slot %d", epoch, slot)
			}
		}
		return event != nil, events.Error()
	}), "wait for the signed sentry vote")
	require.NotNil(t, event)
	require.Equal(t, app.consensusAddress, event.Raw.Address)
	require.Zero(t, event.EpochNumber.Cmp(e))
	require.Zero(t, event.SentryId.Cmp(s))
	require.Equal(t, signer, event.Sentry)
	require.Equal(t, hash, common.Hash(event.PostEpochMachineStateHash))

	receipt, err := client.TransactionReceipt(ctx, event.Raw.TxHash)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
	require.Equal(t, event.Raw.BlockHash, receipt.BlockHash)
	require.Equal(t, event.Raw.BlockNumber, receipt.BlockNumber.Uint64())
	require.Equal(t, event.Raw.TxHash, receipt.TxHash)
	header, err := client.HeaderByNumber(ctx, receipt.BlockNumber)
	require.NoError(t, err)
	require.Equal(t, receipt.BlockHash, header.Hash(), "vote was mined on the canonical chain")
	tx, pending, err := client.TransactionByHash(ctx, receipt.TxHash)
	require.NoError(t, err)
	require.False(t, pending)
	require.Equal(t, &app.consensusAddress, tx.To())
	require.Zero(t, tx.Value().Sign())
	sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	require.NoError(t, err)
	require.Equal(t, signer, sender)
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	require.NoError(t, err)
	method := contract.Methods["submitSentryClaim"]
	require.GreaterOrEqual(t, len(tx.Data()), len(method.ID))
	require.Equal(t, method.ID, tx.Data()[:len(method.ID)])
	want, err := method.Inputs.Pack(e, [32]byte(hash))
	require.NoError(t, err)
	require.Equal(t, want, tx.Data()[len(method.ID):])

	opts := &bind.CallOpts{Context: ctx, BlockHash: receipt.BlockHash}
	voted, err := app.dave.HasSentryClaimedInEpoch(opts, e, s)
	require.NoError(t, err)
	require.True(t, voted)
	total, err := app.dave.GetSentryClaimCount(opts, e, [32]byte(hash))
	require.NoError(t, err)
	require.Zero(t, total.Cmp(new(big.Int).SetUint64(count)))
	t.Logf("sentry vote app=%s epoch=%d slot=%d hash=%s tx=%s block=%d", app.name, epoch, slot, hash, tx.Hash(), event.Raw.BlockNumber)
	return sentryTestVote{receipt: receipt, tx: tx}
}

func mineSentryThrough(ctx context.Context, t testing.TB, client *ethclient.Client, height uint64) {
	t.Helper()
	head, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	if head < height {
		blocks := height - head
		if blocks > maxBlocksToMine {
			t.Fatalf("sentry fixture must not mine more than %d blocks at once, needed %d", maxBlocksToMine, blocks)
			return
		}
		require.NoError(t, anvilMine(ctx, int(blocks)))
	}
}
