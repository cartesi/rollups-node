// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/stretchr/testify/require"
)

// An operator removal deletes the application row, and the repository then returns no application and no error. The
// pending sentry vote of that application is closed: it gets the neutral transaction at its nonce. After the neutral
// consumes the nonce, the ready vote of a sibling application uses the next nonce.
func TestHeldSentryVoteOfRemovedApplicationGetsNeutralAndFreesSibling(t *testing.T) {
	t.Parallel()
	f, _ := newSentryFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	action := confirmedSentryIntent(t, f)
	sibling, siblingEpoch := addSentryVotingSibling(t, f)
	ctx := t.Context()

	// The first application in ID order publishes its vote. The sender now holds that nonce.
	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.published, 1)
	vote := f.backend.published[0]
	require.Equal(t, sentryClaimCalldata(f.epoch.Index, *f.epoch.MachineHash), vote.Data())

	// The operator removes the voting application.
	f.repo.apps = slices.DeleteFunc(f.repo.apps, func(app *model.Application) bool { return app.ID == f.app.ID })

	// The removal closes the held vote: the pass cancels it and the recheck before a send finds it obsolete.
	pass := &deliveryPass{delivery: f.d}
	decision, err := pass.nextForTest(ctx, f.block, &txsender.Current[actionID]{Action: action})
	require.Equal(t, txsender.Cancel[actionID](closedSentryDecision), decision, err)
	require.NoError(t, err)
	eligibility, err := pass.recheckSentryForTest(ctx, f.block, action)
	require.NoError(t, err)
	require.Equal(t, txsender.Obsolete, eligibility)
	// The closure names the removal, not another cause.
	plan, app, err := f.d.fixedSentryPlan(ctx, f.block, f.chainRef(100), action)
	require.NoError(t, err)
	require.Nil(t, app)
	require.True(t, plan.closed)
	require.Equal(t, sentryApplicationRemoved, plan.reason)

	// The next tick replaces the vote with the neutral transaction at the same nonce.
	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.published, 2)
	neutral := f.backend.published[1]
	require.Equal(t, vote.Nonce(), neutral.Nonce())
	require.Equal(t, f.d.txOptsFactory.From(), *neutral.To())
	require.Empty(t, neutral.Data())
	require.Zero(t, neutral.Value().Sign())

	// The neutral is mined and consumes the nonce. The next tick publishes the sibling's vote at the next nonce.
	f.backend.nonce++
	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.published, 3)
	siblingVote := f.backend.published[2]
	require.Equal(t, vote.Nonce()+1, siblingVote.Nonce())
	require.Equal(t, sibling.IConsensusAddress, *siblingVote.To())
	require.Equal(t, sentryClaimCalldata(siblingEpoch.Index, *siblingEpoch.MachineHash), siblingVote.Data())
}

// applicationReadFailure fails every application read with err.
type applicationReadFailure struct {
	*deliveryRepoFake
	err error
}

func (r *applicationReadFailure) GetApplication(context.Context, string) (*model.Application, error) {
	return nil, r.err
}

// A failed application read is unknown evidence, not a removal: the held vote waits, and the node does not release it.
func TestHeldSentryVoteWaitsWhenApplicationReadFails(t *testing.T) {
	t.Parallel()
	f, _ := newSentryFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	action := confirmedSentryIntent(t, f)
	readErr := errors.New("application read failed")
	f.d.repository = &applicationReadFailure{deliveryRepoFake: f.repo, err: readErr}

	pass := &deliveryPass{delivery: f.d}
	decision, err := pass.nextForTest(t.Context(), f.block, &txsender.Current[actionID]{Action: action})
	require.ErrorIs(t, err, readErr)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Equal(t, txsender.Wait[actionID]("current sentry eligibility is unavailable"), decision)
	eligibility, err := pass.recheckSentryForTest(t.Context(), f.block, action)
	require.ErrorIs(t, err, readErr)
	require.Equal(t, txsender.ProtocolWait, eligibility)
}
