// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"
	"math/big"

	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

func newDelivery(
	_ context.Context, c *CreateInfo, s *Service, _ *PersistentConfig, chainID *big.Int,
) (*delivery, error) {
	if c.AdapterFactory != nil {
		s.adapterFactory = c.AdapterFactory
	} else {
		client, ok := s.client.(*ethclient.Client)
		if !ok {
			return nil, fmt.Errorf("EthClient must be *ethclient.Client when AdapterFactory is not provided")
		}
		s.adapterFactory = NewDefaultAdapterFactory(client)
	}
	policy := txsender.RuntimePolicy()
	var err error
	if s.submissionEnabled {
		policy, err = deliveryPolicy(c.Config)
		if err != nil {
			return nil, fmt.Errorf("PRT transaction policy: %w", err)
		}
	}
	d := &delivery{
		Service: s, deliveryPolicy: policy,
		deliverySweeps: map[actionKind]*applicationSweep{},
	}
	d.rootBondRecoveryScans = make(map[int64]*rootBondRecoveryScan)
	switch {
	case !c.Config.FeatureSentryEnabled:
		s.Logger.Info("PRT sentry configuration", "condition", "prt_sentry_config", "effective", "off")
	case !s.submissionEnabled:
		s.Logger.Warn("PRT sentry configuration", "condition", "prt_sentry_config", "effective", "reader")
	default:
		d.sentry = newSentryDiagnostics()
		s.Logger.Info("PRT sentry configuration", "condition", "prt_sentry_config", "effective", "on")
	}
	if !s.submissionEnabled {
		return d, nil
	}
	backend := c.DeliveryBackend
	if backend == nil {
		client, ok := s.client.(*ethclient.Client)
		if !ok {
			return nil, fmt.Errorf("PRT submission needs a concrete Ethereum client or explicit DeliveryBackend")
		}
		backend = txsender.ProtectedClient{Client: client}
	}
	d.deliveryBackend = backend
	d.disputeRows = c.Repository
	d.rootSamples = c.Repository
	d.childOpenings = c.Repository
	d.childAttempts = c.Repository
	d.childArtifacts = c.Repository
	d.disputeBonds = c.Repository
	d.disputeBudget = disputeBudget{
		preparation:        c.Config.PrtDisputeProofPreparationBlocks,
		proofPublication:   c.Config.PrtDisputeProofPublicationBlocks,
		timeoutPublication: c.Config.PrtDisputeTimeoutPublicationBlocks,
	}
	d.childRecoveryAfter = make(map[int64]*common.Address)
	d.disputeAttempts = make(chan knownDisputeAttempt, disputeReceiptQueue)
	replay := new(machine.PrivateReplay)
	d.disputeReplay = &disputeReplay{inputs: c.Repository, readContext: d.disputeReadContext,
		loader: snapshot.NewPrivateLoader(c.Repository, c.Config.SnapshotsDir, s.Logger, replay), logger: s.Logger}
	wake := make(chan struct{}, 1)
	d.disputeWorker = &disputeWorker{logger: s.Logger, runtime: replay, prepBlocks: d.disputeBudget.preparation,
		wake: wake, retryDelay: s.pollInterval}
	d.storedDisputeWorker = &disputeWorker{logger: s.Logger, wake: wake, retryDelay: s.pollInterval}
	d.sender, err = txsender.New[actionID](backend, s.txOptsFactory, chainID.Uint64(), policy, d.guardPublication, s.Logger)
	if err != nil {
		return nil, fmt.Errorf("PRT transaction sender: %w", err)
	}
	return d, nil
}
