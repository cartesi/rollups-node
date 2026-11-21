// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

// The guardian forecloses an application after the node posted its root join.
// The chain shows the foreclosure at each later action block. Each read of the
// posted join finds one of these forms of evidence in the stored application.
type foreclosureEvidence string

const (
	// No stored foreclosure block: only IApplication.isForeclosed() at the action block.
	latestOnlyForeclosure foreclosureEvidence = "latest only"
	// The EVM Reader stored a foreclosure block above the action block.
	foreclosureAboveAction foreclosureEvidence = "stored above the action block"
	// The EVM Reader stored a foreclosure block at the action block.
	validatedForeclosure foreclosureEvidence = "stored at the action block"
)

func setForeclosureEvidence(app *model.Application, block txsender.BlockRef, evidence foreclosureEvidence) {
	switch evidence {
	case latestOnlyForeclosure:
		app.ForecloseBlock = 0
	case foreclosureAboveAction:
		app.ForecloseBlock = block.Number + 1
	case validatedForeclosure:
		app.ForecloseBlock = block.Number
	}
}

type heldForeclosureBackend struct {
	*deliveryBackendFake
	application          common.Address
	selector, foreclosed []byte
	foreclosedFrom       uint64
}

func (b *heldForeclosureBackend) Call(ctx context.Context, msg ethereum.CallMsg, head txsender.BlockRef) ([]byte, error) {
	if b.foreclosedFrom != 0 && head.Number >= b.foreclosedFrom && msg.To != nil && *msg.To == b.application &&
		bytes.Equal(msg.Data, b.selector) {
		return b.foreclosed, nil
	}
	return b.deliveryBackendFake.Call(ctx, msg, head)
}

func newHeldForeclosureBackend(t *testing.T, f *deliveryFixture, app common.Address) *heldForeclosureBackend {
	t.Helper()
	abi, err := iapplication.IApplicationMetaData.GetAbi()
	require.NoError(t, err)
	method := abi.Methods["isForeclosed"]
	output, err := method.Outputs.Pack(true)
	require.NoError(t, err)
	backend := &heldForeclosureBackend{deliveryBackendFake: f.backend, application: app, selector: method.ID, foreclosed: output}
	f.d.deliveryBackend = backend
	return backend
}

func TestPendingRootJoinClassifiesForeclosureEvidenceAtTheActionBlock(t *testing.T) {
	for _, test := range []struct {
		evidence   foreclosureEvidence
		conclusive bool
	}{
		{evidence: latestOnlyForeclosure},
		{evidence: foreclosureAboveAction},
		{evidence: validatedForeclosure, conclusive: true},
	} {
		t.Run(string(test.evidence), func(t *testing.T) {
			f, held, _ := preparePRTAction(t, joinTournament)
			newHeldForeclosureBackend(t, f, f.app.IApplicationAddress).foreclosedFrom = f.block.Number
			setForeclosureEvidence(f.app, f.block, test.evidence)
			call, err := f.d.planEpochAction(t.Context(), f.app, joinTournament, f.block, f.chainRef(100), &held.Key)
			require.Nil(t, call)
			switch test.evidence {
			case latestOnlyForeclosure:
				require.Equal(t, errProtocolWait, err)
			case foreclosureAboveAction:
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.NotErrorAs(t, err, new(*model.DeploymentRefusal))
			case validatedForeclosure:
				var refusal *model.DeploymentRefusal
				require.ErrorAs(t, err, &refusal)
				require.True(t, refusal.Conclusive)
			}
			_, eligibility, err := f.d.decide(t.Context(), f.block, held.Key, f.d.observedFacts)
			require.Equal(t, txsender.ProtocolWait, eligibility)
			if test.conclusive {
				require.Equal(t, errDisputeInactive, err)
			} else {
				require.ErrorIs(t, err, txsender.ErrInconclusive)
			}
		})
	}
}

func TestPendingRootJoinPriorityUsesForeclosureEvidenceAtEachRead(t *testing.T) {
	for _, test := range []struct {
		name          string
		heldAllowance uint64
		afterSigning  foreclosureEvidence
	}{
		{name: "policy proof releases the nonce to a later join", heldAllowance: 49, afterSigning: validatedForeclosure},
		{name: "policy proof releases the nonce to an equal deadline", heldAllowance: 50, afterSigning: validatedForeclosure},
		{name: "later join waits when the policy proof is lost", heldAllowance: 49, afterSigning: latestOnlyForeclosure},
		{name: "equal deadline waits when the policy proof is lost", heldAllowance: 50, afterSigning: latestOnlyForeclosure},
		{name: "later join waits for a proof above the action block", heldAllowance: 49, afterSigning: foreclosureAboveAction},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			f, later, view := preparePRTAction(t, joinTournament)
			heldApp := addDeliveryJoinCandidate(f, 8, test.heldAllowance)
			held, err := f.d.planAction(ctx, heldApp, joinTournament, f.block, f.chainRef(100))
			require.NoError(t, err)
			require.NotNil(t, held)
			require.Equal(t, uint64(100)+test.heldAllowance, held.Deadline)
			require.Equal(t, uint64(150), later.Deadline)
			require.NotEqual(t, held.Key, later.Key)

			backend := newHeldForeclosureBackend(t, f, heldApp.IApplicationAddress)
			signatures := 0
			factory := deliverySigningFactory{TransactOptsFactory: f.d.txOptsFactory, afterSign: func() {
				signatures++
				if signatures == 2 {
					// The read after signing finds other evidence at the same action block.
					setForeclosureEvidence(heldApp, f.block, test.afterSigning)
				}
			}}
			f.d.sender, err = txsender.New[actionID](backend, factory, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
			require.NoError(t, err)
			original := submitPRTAction(t, f, *held)
			require.Equal(t, held.Deadline, f.d.diagnostics.pendingDeadline(held.Key))

			updatePRTView(f, f.block.Number+1, view)
			backend.foreclosedFrom = f.block.Number
			for _, evidence := range []foreclosureEvidence{latestOnlyForeclosure, foreclosureAboveAction} {
				setForeclosureEvidence(heldApp, f.block, evidence)
				pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{later},
					planningPolicy: f.d.observedFacts}
				waiting, err := f.d.sender.PublishNext(ctx, pass)
				if evidence == foreclosureAboveAction {
					// The planner reports an unresolved stored view as an error of the pass.
					require.ErrorIs(t, err, txsender.ErrInconclusive)
				} else {
					require.NoError(t, err)
				}
				require.False(t, waiting.Attempted)
				require.Equal(t, original.Current, waiting.Current)
				require.Len(t, f.backend.published, 1)
				require.Equal(t, 1, signatures, "foreclosure %s must stop the candidate before signing", evidence)
			}

			setForeclosureEvidence(heldApp, f.block, validatedForeclosure)
			pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{later},
				planningPolicy: f.d.observedFacts}
			report, err := f.d.sender.PublishNext(ctx, pass)
			require.Equal(t, 2, signatures, "the policy proof must let the candidate reach signing")
			require.Equal(t, original.Nonce, report.Nonce)
			if test.afterSigning != validatedForeclosure {
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.False(t, report.Attempted)
				require.True(t, pass.priorityChanged)
				require.Equal(t, original.Current, report.Current)
				require.Len(t, f.backend.published, 1, "the read after signing must block the replacement before POST")

				// The publisher records the refusal and requeues the candidate on a priority change.
				f.d.recordLiveProgress(report, pass.selected, pass.held, err)
				require.NotNil(t, pass.selected)
				pass.candidates = append(pass.candidates, *pass.selected)
				pass.selected, pass.held, pass.priorityChanged = nil, nil, false
				again, err := f.d.sender.PublishNext(ctx, pass)
				if test.afterSigning == foreclosureAboveAction {
					require.ErrorIs(t, err, txsender.ErrInconclusive)
				} else {
					require.NoError(t, err)
				}
				require.False(t, again.Attempted, "the candidate must still wait on the next pass")
				require.Equal(t, original.Current, again.Current)
				require.Equal(t, 2, signatures)
				require.Len(t, f.backend.published, 1)
				require.Equal(t, held.Deadline, f.d.diagnostics.pendingDeadline(held.Key))
				return
			}
			require.NoError(t, err)
			require.True(t, report.Attempted)
			require.NotNil(t, report.Current)
			require.Equal(t, later.Key, report.Current.Action)
			require.Len(t, f.backend.published, 2)
			posted := f.backend.published[1]
			require.Equal(t, original.Nonce, posted.Nonce())
			require.Equal(t, &later.To, posted.To())
			require.Equal(t, later.Data, posted.Data())
		})
	}
}
