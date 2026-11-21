// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package validator

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/merkle/merkletest"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/internal/validator"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/suite"
)

// The maximum height for the Merkle tree of all outputs produced
// by an application
const MAX_OUTPUT_TREE_HEIGHT = merkle.TREE_DEPTH //nolint: revive

const testTimeout = 300 * time.Second

func TestMain(m *testing.M) {
	endpoint, err := db.GetTestDatabaseEndpoint()
	if err != nil {
		os.Exit(m.Run())
	}
	release, err := db.LockTestPostgres(context.Background(), endpoint)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	release()
	os.Exit(code)
}

type ValidatorRepositoryIntegrationSuite struct {
	suite.Suite
	ctx              context.Context
	cancel           context.CancelFunc
	validator        *validator.Service
	repository       repository.Repository
	postgresEndpoint config.Redacted[string]
}

func TestValidatorRepositoryIntegration(t *testing.T) {
	suite.Run(t, new(ValidatorRepositoryIntegrationSuite))
}

func (s *ValidatorRepositoryIntegrationSuite) SetupSuite() {
	s.ctx, s.cancel = context.WithTimeout(context.Background(), testTimeout)

	var err error
	s.postgresEndpoint.Value, err = db.GetTestDatabaseEndpoint()
	s.Require().Nil(err)

	err = db.SetupTestPostgres(s.postgresEndpoint.Value)
	s.Require().Nil(err)
}

func (s *ValidatorRepositoryIntegrationSuite) SetupSubTest() {
	var err error
	s.repository, err = factory.NewRepositoryFromConnectionString(s.ctx, s.postgresEndpoint.Value)
	s.Require().Nil(err)

	err = db.SetupTestPostgres(s.postgresEndpoint.Value)
	s.Require().Nil(err)

	serviceArgs := validator.CreateInfo{
		Config:     config.ValidatorConfig{LogLevel: slog.LevelDebug},
		Repository: s.repository,
	}
	srv, err := validator.Create(context.Background(), &serviceArgs)
	s.validator = srv.(*validator.Service)
	s.Require().Nil(err)
}

func (s *ValidatorRepositoryIntegrationSuite) TearDownSubTest() {
	s.repository.Close()
}

func (s *ValidatorRepositoryIntegrationSuite) TearDownSuite() {
	// TODO reset database and anvil
	s.cancel()
}

func (s *ValidatorRepositoryIntegrationSuite) TestItReturnsPristineClaim() {
	pristineRootHash, _, err := merkletest.CreateProofs(nil, merkle.TREE_DEPTH)
	s.Nil(err)

	s.Run("WhenThereAreNoOutputsAndNoPreviousEpoch", func() {
		app := &model.Application{
			Name:                "test-app",
			IApplicationAddress: common.BytesToAddress([]byte("deadbeef")),
			IConsensusAddress:   common.BytesToAddress([]byte("beadbeef")),
			TemplateHash:        common.BytesToHash([]byte("template")),
			TemplateURI:         "/template/path",
			EpochLength:         10,
			Enabled:             true,
			Status:              model.ApplicationStatus_OK,
			ConsensusType:       model.Consensus_Authority,
		}
		appID, err := s.repository.CreateApplication(s.ctx, app, repository.ApplicationCreateOptions{})
		s.Require().Nil(err)
		app.ID = appID

		epoch := model.Epoch{
			ApplicationID:        app.ID,
			Index:                0,
			VirtualIndex:         0,
			InputIndexLowerBound: 0,
			InputIndexUpperBound: 1,
			Status:               model.EpochStatus_Closed,
			FirstBlock:           0,
			LastBlock:            9,
		}

		input := model.Input{
			Index:           0,
			BlockNumber:     9,
			RawData:         []byte("data"),
			Status:          model.InputCompletionStatus_None,
			TransactionHash: common.BigToHash(big.NewInt(0)),
		}

		var epochInputMap = make(map[*model.Epoch][]*model.Input)
		epochInputMap[&epoch] = []*model.Input{&input}
		err = s.repository.CreateEpochsAndInputs(s.ctx, app.IApplicationAddress.String(), epochInputMap, 10)
		s.Require().Nil(err)

		// Store the input advance result
		advanceResult := model.AdvanceResult{
			InputIndex: input.Index,
			Status:     model.InputCompletionStatus_Accepted,
			StateProof: repotest.KeccakStateProof(pristineRootHash),
		}
		err = s.storeAdvanceAndPublishEpoch(app, &advanceResult)
		s.Require().Nil(err)

		_, err = s.validator.Tick(s.ctx)
		s.Require().NoError(err)

		updatedEpoch, err := s.repository.GetEpoch(s.ctx, app.IApplicationAddress.String(), epoch.Index)
		s.Require().Nil(err)
		s.Require().NotNil(updatedEpoch)
		s.Require().NotNil(updatedEpoch.TxBufferDataBlock)

		// epoch status was updated
		s.Equal(model.EpochStatus_ClaimComputed, updatedEpoch.Status)
		// claim is pristine claim
		s.Equal(pristineRootHash, *updatedEpoch.TxBufferDataBlock)
	})
}

func (s *ValidatorRepositoryIntegrationSuite) TestItReturnsPreviousClaim() {
	pristineRootHash, _, err := merkletest.CreateProofs(nil, merkle.TREE_DEPTH)
	s.Nil(err)

	s.Run("WhenThereAreNoOutputsAndThereIsAPreviousEpoch", func() {
		app := &model.Application{
			Name:                "test-app",
			IApplicationAddress: common.BytesToAddress([]byte("deadbeef")),
			IConsensusAddress:   common.BytesToAddress([]byte("beadbeef")),
			TemplateHash:        common.BytesToHash([]byte("template")),
			TemplateURI:         "/template/path",
			EpochLength:         10,
			Enabled:             true,
			Status:              model.ApplicationStatus_OK,
			ConsensusType:       model.Consensus_Authority,
		}
		appID, err := s.repository.CreateApplication(s.ctx, app, repository.ApplicationCreateOptions{})
		s.Require().Nil(err)
		app.ID = appID

		// insert the first epoch — will be advanced to CLAIM_COMPUTED
		// via StoreClaimAndProofs after storing the advance result
		firstEpochClaim := pristineRootHash
		firstEpoch := model.Epoch{
			ApplicationID:        app.ID,
			Index:                0,
			VirtualIndex:         0,
			InputIndexLowerBound: 0,
			InputIndexUpperBound: 1,
			Status:               model.EpochStatus_Closed,
			FirstBlock:           0,
			LastBlock:            9,
		}

		// we add an input to the epoch because they must have at least one and
		// because without it the claim hash check will fail
		firstEpochInput := model.Input{
			EpochIndex:      firstEpoch.Index,
			Index:           0,
			BlockNumber:     9,
			RawData:         []byte("data"),
			Status:          model.InputCompletionStatus_None,
			TransactionHash: common.BigToHash(big.NewInt(0)),
		}

		// create the second epoch with no outputs
		secondEpoch := model.Epoch{
			ApplicationID:        app.ID,
			Index:                1,
			VirtualIndex:         1,
			InputIndexLowerBound: 1,
			InputIndexUpperBound: 2,
			Status:               model.EpochStatus_Closed,
			FirstBlock:           10,
			LastBlock:            19,
		}

		secondEpochInput := model.Input{
			EpochIndex:      secondEpoch.Index,
			Index:           1,
			BlockNumber:     19,
			RawData:         []byte("data2"),
			Status:          model.InputCompletionStatus_None,
			TransactionHash: common.BigToHash(big.NewInt(1)),
		}

		var epochInputMap = make(map[*model.Epoch][]*model.Input)
		epochInputMap[&firstEpoch] = []*model.Input{&firstEpochInput}
		epochInputMap[&secondEpoch] = []*model.Input{&secondEpochInput}
		err = s.repository.CreateEpochsAndInputs(s.ctx, app.IApplicationAddress.String(), epochInputMap, 20)
		s.Require().Nil(err)

		// Store the input advance result
		advanceResult := model.AdvanceResult{
			EpochIndex: firstEpochInput.EpochIndex,
			InputIndex: firstEpochInput.Index,
			Status:     model.InputCompletionStatus_Accepted,
			StateProof: repotest.KeccakStateProof(firstEpochClaim),
		}
		err = s.storeAdvanceAndPublishEpoch(app, &advanceResult)
		s.Require().Nil(err)

		firstEpoch.TxBufferDataBlock = &firstEpochClaim
		firstEpoch.CalculatedOutputsRoot = &firstEpochClaim
		err = s.repository.StoreClaimAndProofs(s.ctx, &firstEpoch, nil)
		s.Require().Nil(err)

		// Store the input advance result
		advanceResult = model.AdvanceResult{
			EpochIndex: secondEpochInput.EpochIndex,
			InputIndex: secondEpochInput.Index,
			Status:     model.InputCompletionStatus_Accepted,
			// since there are no new outputs in the second epoch,
			// the machine TxBufferDataBlock will remain the same
			StateProof: repotest.KeccakStateProof(firstEpochClaim),
		}
		err = s.storeAdvanceAndPublishEpoch(app, &advanceResult)
		s.Require().Nil(err)

		_, err = s.validator.Tick(s.ctx)
		s.Require().NoError(err)

		updatedEpoch, err := s.repository.GetEpoch(s.ctx, app.IApplicationAddress.String(), secondEpoch.Index)
		s.Require().Nil(err)
		s.Require().NotNil(updatedEpoch)
		s.Require().NotNil(updatedEpoch.TxBufferDataBlock)

		// epoch status was updated
		s.Equal(model.EpochStatus_ClaimComputed, updatedEpoch.Status)
		// claim is the same from previous epoch
		s.Equal(firstEpochClaim, *updatedEpoch.TxBufferDataBlock)
	})
}

func (s *ValidatorRepositoryIntegrationSuite) TestItReturnsANewClaimAndProofs() {
	s.Run("WhenThereAreOutputsAndNoPreviousEpoch", func() {
		app := &model.Application{
			Name:                "test-app",
			IApplicationAddress: common.BytesToAddress([]byte("deadbeef")),
			IConsensusAddress:   common.BytesToAddress([]byte("beadbeef")),
			TemplateHash:        common.BytesToHash([]byte("template")),
			TemplateURI:         "/template/path",
			EpochLength:         10,
			Enabled:             true,
			Status:              model.ApplicationStatus_OK,
			ConsensusType:       model.Consensus_Authority,
		}
		appID, err := s.repository.CreateApplication(s.ctx, app, repository.ApplicationCreateOptions{})
		s.Require().Nil(err)
		app.ID = appID

		epoch := model.Epoch{
			ApplicationID:        app.ID,
			Index:                0,
			VirtualIndex:         0,
			InputIndexLowerBound: 0,
			InputIndexUpperBound: 1,
			Status:               model.EpochStatus_Closed,
			FirstBlock:           10,
			LastBlock:            19,
		}

		input := model.Input{
			Index:           0,
			BlockNumber:     19,
			RawData:         []byte("data"),
			Status:          model.InputCompletionStatus_None,
			TransactionHash: common.BigToHash(big.NewInt(0)),
		}

		var epochInputMap = make(map[*model.Epoch][]*model.Input)
		epochInputMap[&epoch] = []*model.Input{&input}
		err = s.repository.CreateEpochsAndInputs(s.ctx, app.IApplicationAddress.String(), epochInputMap, 10)
		s.Require().Nil(err)

		outputRawData := []byte("output")
		output := model.Output{
			RawData: outputRawData,
		}

		// calculate the expected claim and proofs
		expectedOutputHash := crypto.Keccak256Hash(outputRawData)
		expectedClaim, expectedProofs, err := merkletest.CreateProofs(
			[]common.Hash{expectedOutputHash},
			MAX_OUTPUT_TREE_HEIGHT,
		)
		s.Require().Nil(err)
		s.Require().NotNil(expectedClaim)
		s.Require().NotNil(expectedProofs)

		// Store the input advance result
		advanceResult := model.AdvanceResult{
			InputIndex: input.Index,
			Status:     model.InputCompletionStatus_Accepted,
			Outputs:    [][]byte{outputRawData},
			StateProof: repotest.KeccakStateProof(expectedClaim),
		}
		err = s.storeAdvanceAndPublishEpoch(app, &advanceResult)
		s.Require().Nil(err)

		_, err = s.validator.Tick(s.ctx)
		s.Require().NoError(err)

		updatedEpoch, err := s.repository.GetEpoch(s.ctx, app.IApplicationAddress.String(), epoch.Index)
		s.Require().Nil(err)
		s.Require().NotNil(updatedEpoch)
		s.Require().NotNil(updatedEpoch.TxBufferDataBlock)

		// epoch status was updated
		s.Equal(model.EpochStatus_ClaimComputed, updatedEpoch.Status)
		// claim is the expected new claim
		s.Equal(expectedClaim, *updatedEpoch.TxBufferDataBlock)

		updatedOutput, err := s.repository.GetOutput(s.ctx, app.IApplicationAddress.String(), output.Index)
		s.Require().Nil(err)
		s.Require().NotNil(updatedOutput)
		s.Require().NotNil(updatedOutput.Hash)

		// output was updated with its hash
		s.Equal(expectedOutputHash, *updatedOutput.Hash)
		// output has proof
		s.Len(updatedOutput.OutputHashesSiblings, MAX_OUTPUT_TREE_HEIGHT)
	})

	s.Run("WhenThereAreOutputsAndAPreviousEpoch", func() {
		app := &model.Application{
			Name:                "test-app",
			IApplicationAddress: common.BytesToAddress([]byte("deadbeef")),
			IConsensusAddress:   common.BytesToAddress([]byte("beadbeef")),
			TemplateHash:        common.BytesToHash([]byte("template")),
			TemplateURI:         "/template/path",
			EpochLength:         10,
			Enabled:             true,
			Status:              model.ApplicationStatus_OK,
			ConsensusType:       model.Consensus_Authority,
		}
		appID, err := s.repository.CreateApplication(s.ctx, app, repository.ApplicationCreateOptions{})
		s.Require().Nil(err)
		app.ID = appID

		firstEpoch := model.Epoch{
			ApplicationID:        app.ID,
			Index:                0,
			VirtualIndex:         0,
			InputIndexLowerBound: 0,
			InputIndexUpperBound: 1,
			Status:               model.EpochStatus_Closed,
			FirstBlock:           0,
			LastBlock:            9,
		}

		firstInput := model.Input{
			Index:           0,
			BlockNumber:     9,
			RawData:         []byte("data"),
			Status:          model.InputCompletionStatus_None,
			TransactionHash: common.BigToHash(big.NewInt(0)),
		}

		var epochInputMap = make(map[*model.Epoch][]*model.Input)
		epochInputMap[&firstEpoch] = []*model.Input{&firstInput}
		err = s.repository.CreateEpochsAndInputs(s.ctx, app.IApplicationAddress.String(), epochInputMap, 10)
		s.Require().Nil(err)

		firstOutputData := []byte("output1")
		firstOutputHash := crypto.Keccak256Hash(firstOutputData)
		firstOutput := model.Output{
			InputEpochApplicationID: app.ID,
			InputIndex:              firstInput.Index,
			Index:                   0,
			RawData:                 firstOutputData,
			Hash:                    &firstOutputHash,
		}

		// calculate first epoch claim
		firstEpochClaim, firstEpochProofs, err := merkletest.CreateProofs(
			[]common.Hash{firstOutputHash},
			MAX_OUTPUT_TREE_HEIGHT,
		)
		s.Require().Nil(err)
		s.Require().NotNil(firstEpochClaim)

		advanceResult := model.AdvanceResult{
			InputIndex: firstInput.Index,
			Status:     model.InputCompletionStatus_Accepted,
			Outputs:    [][]byte{firstOutputData},
			StateProof: repotest.KeccakStateProof(firstEpochClaim),
		}
		err = s.storeAdvanceAndPublishEpoch(app, &advanceResult)
		s.Require().Nil(err)

		// update epoch with its claim and insert it in the db
		firstEpoch.TxBufferDataBlock = &firstEpochClaim
		firstEpoch.CalculatedOutputsRoot = &firstEpochClaim
		firstOutput.OutputHashesSiblings = firstEpochProofs
		err = s.repository.StoreClaimAndProofs(s.ctx, &firstEpoch, repotest.WriteProofs(&firstOutput))
		s.Require().Nil(err)

		// setup second epoch
		secondEpoch := model.Epoch{
			ApplicationID:        app.ID,
			Index:                1,
			VirtualIndex:         1,
			InputIndexLowerBound: 1,
			InputIndexUpperBound: 2,
			Status:               model.EpochStatus_Closed,
			FirstBlock:           10,
			LastBlock:            19,
		}

		secondInput := model.Input{
			EpochIndex:      secondEpoch.Index,
			Index:           1,
			BlockNumber:     19,
			RawData:         []byte("data2"),
			Status:          model.InputCompletionStatus_None,
			TransactionHash: common.BigToHash(big.NewInt(1)),
		}

		epochInputMap = make(map[*model.Epoch][]*model.Input)
		epochInputMap[&secondEpoch] = []*model.Input{&secondInput}
		err = s.repository.CreateEpochsAndInputs(s.ctx, app.IApplicationAddress.String(), epochInputMap, 20)
		s.Require().Nil(err)

		// calculate the expected claim
		secondOutputData := []byte("output2")
		secondOutputHash := crypto.Keccak256Hash(secondOutputData)
		expectedEpochClaim, expectedProofs, err := merkletest.CreateProofs(
			[]common.Hash{firstOutputHash, secondOutputHash},
			MAX_OUTPUT_TREE_HEIGHT,
		)
		s.Require().Nil(err)
		s.Require().NotNil(expectedEpochClaim)
		s.Require().NotNil(expectedProofs)

		advanceResult = model.AdvanceResult{
			EpochIndex: secondInput.EpochIndex,
			InputIndex: secondInput.Index,
			Status:     model.InputCompletionStatus_Accepted,
			Outputs:    [][]byte{secondOutputData},
			StateProof: repotest.KeccakStateProof(expectedEpochClaim),
		}
		err = s.storeAdvanceAndPublishEpoch(app, &advanceResult)
		s.Require().Nil(err)

		_, err = s.validator.Tick(s.ctx)
		s.Require().NoError(err)

		updatedSecondEpoch, err := s.repository.GetEpoch(
			s.ctx,
			app.IApplicationAddress.String(),
			secondEpoch.Index,
		)
		s.Require().Nil(err)
		s.Require().NotNil(updatedSecondEpoch)
		s.Require().NotNil(updatedSecondEpoch.TxBufferDataBlock)

		// assert epoch status was changed
		s.Equal(model.EpochStatus_ClaimComputed, updatedSecondEpoch.Status)
		// assert second epoch claim is a new claim
		s.NotEqual(firstEpochClaim, *updatedSecondEpoch.TxBufferDataBlock)
		s.Equal(expectedEpochClaim, *updatedSecondEpoch.TxBufferDataBlock)

		updatedSecondOutput, err := s.repository.GetOutput(
			s.ctx,
			app.IApplicationAddress.String(),
			1,
		)
		s.Require().Nil(err)
		s.Require().NotNil(updatedSecondOutput)
		s.Require().NotNil(updatedSecondOutput.Hash)

		// assert output hash was updated
		s.Equal(secondOutputHash, *updatedSecondOutput.Hash)
		// assert output has proof
		s.Len(updatedSecondOutput.OutputHashesSiblings, MAX_OUTPUT_TREE_HEIGHT)
	})
}

func completeStateProof(machineHash, txBufferDataBlock common.Hash) model.StateProof {
	return model.StateProof{
		MachineHash:       machineHash,
		TxBufferDataBlock: txBufferDataBlock,
		TxBufferProof:     make([][32]byte, model.StateProofSiblingCount),
		IflagsYProof:      make([][32]byte, model.StateProofSiblingCount),
		HtifTohostProof:   make([][32]byte, model.StateProofSiblingCount),
	}
}

func (s *ValidatorRepositoryIntegrationSuite) storeAdvanceAndPublishEpoch(
	app *model.Application,
	result *model.AdvanceResult,
) error {
	if err := s.repository.StoreAdvanceResult(s.ctx, app.ID, result); err != nil {
		return err
	}
	return s.repository.UpdateEpochInputsProcessed(
		s.ctx,
		app.ID,
		app.IApplicationAddress.String(),
		result.EpochIndex,
		&result.StateProof,
		repotest.SnapshotBoundary(result.InputIndex+1),
	)
}

func (s *ValidatorRepositoryIntegrationSuite) TestPagedDaveCommitments() {
	s.Run("two epochs with a page boundary", func() {
		pristine, _, err := merkletest.CreateProofs(nil, merkle.TREE_DEPTH)
		s.Require().NoError(err)
		app := &model.Application{
			Name: "paged-dave", IApplicationAddress: common.HexToAddress("0x1234"),
			IConsensusAddress: common.HexToAddress("0x5678"), TemplateHash: common.HexToHash("0xabcd"),
			TemplateURI: "/template/path", EpochLength: 10, Enabled: true,
			Status: model.ApplicationStatus_OK, ConsensusType: model.Consensus_PRT,
		}
		_, err = s.repository.CreateApplication(s.ctx, app, repository.ApplicationCreateOptions{})
		s.Require().NoError(err)
		app, err = s.repository.GetApplication(s.ctx, app.Name)
		s.Require().NoError(err)
		s.Require().NotNil(app)
		epochs := make([]*model.Epoch, 0, 2)
		inputs := make(map[*model.Epoch][]*model.Input)
		for index := range uint64(2) {
			epoch := &model.Epoch{ApplicationID: app.ID, Index: index, VirtualIndex: index,
				Status: model.EpochStatus_Closed, FirstBlock: index * 10, LastBlock: index*10 + 9,
				InputIndexLowerBound: index, InputIndexUpperBound: index + 1}
			input := &model.Input{Index: index, EpochIndex: index, BlockNumber: index*10 + 1,
				RawData: []byte{byte(index)}, Status: model.InputCompletionStatus_None,
				TransactionHash: common.BigToHash(new(big.Int).SetUint64(index + 1))}
			epochs = append(epochs, epoch)
			inputs[epoch] = []*model.Input{input}
		}
		s.Require().NoError(s.repository.CreateEpochsAndInputs(s.ctx, app.Name, inputs, 20))
		expected := make([]common.Hash, len(epochs))
		expectedProofs := make([][]common.Hash, len(epochs))
		for index, epoch := range epochs {
			count := 3
			if index == 0 {
				count = 10007
			}
			hashes := make([][32]byte, count)
			for i := range hashes {
				hashes[i] = crypto.Keccak256Hash([]byte(fmt.Sprintf("epoch-%d-entry-%d", index, i)))
			}
			final := crypto.Keccak256Hash([]byte(fmt.Sprintf("epoch-%d-final", index)))
			proof := completeStateProof(final, pristine)
			result := &model.AdvanceResult{EpochIndex: epoch.Index, InputIndex: epoch.InputIndexLowerBound,
				Status: model.InputCompletionStatus_Accepted, IsDaveConsensus: true,
				StateProof: proof, PeriodicStateHashes: hashes,
				PaddingRepetitions: model.InputHashCollectionCapacity - uint64(len(hashes))}
			s.Require().NoError(s.repository.StoreAdvanceResult(s.ctx, app.ID, result))
			s.Require().NoError(s.repository.UpdateEpochInputsProcessed(s.ctx, app.ID, app.Name, epoch.Index, &proof,
				repotest.SnapshotBoundary(epoch.InputIndexUpperBound)))
			runs := make([]merkletest.Run, 0, len(hashes)+1)
			for _, hash := range hashes {
				runs = append(runs, merkletest.Run{Hash: hash, Count: 1})
			}
			runs = append(runs, merkletest.Run{
				Hash:  model.FinalStateEntry(final),
				Count: result.PaddingRepetitions + ((model.MaxAdvanceStatesPerEpoch - 1) << model.Log2InputHashCollectionCapacity),
			})
			expected[index] = merkletest.Root(runs, 48)
			_, upper := merkletest.LastProof(runs, 48)
			hash := final
			for range 6 {
				expectedProofs[index] = append(expectedProofs[index], hash)
				hash = crypto.Keccak256Hash(hash[:], hash[:])
			}
			expectedProofs[index] = append(expectedProofs[index], upper...)

		}
		_, err = s.validator.Tick(s.ctx)
		s.Require().NoError(err)
		for index, epoch := range epochs {
			stored, err := s.repository.GetEpoch(s.ctx, app.Name, epoch.Index)
			s.Require().NoError(err)
			s.Require().Equal(model.EpochStatus_ClaimComputed, stored.Status)
			s.Require().Equal(expected[index], *stored.Commitment)
			s.Equal(expectedProofs[index], stored.CommitmentProof)
		}
	})
}
