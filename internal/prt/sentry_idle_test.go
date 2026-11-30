// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

// TestSentryPlanConclusiveFollowsTheModelIdleRule compares the effect of a result of another
// application on the optional sentry turn with the idle rule of PRTSentry (CanUseIdlePass and
// SiblingWorkPending in spec/node/sentry/PRTSentry.tla). "Open" means that the result does not
// close the optional turn. In the model, a new stage or accept of the sibling closes the turn
// only when the node can send it: a wait on its field, also after a failed read, and a
// foreclosure at the action block leave the turn open. The model has no other work of the
// sibling and no other cause. A row without a model rule follows the decided rules of the epoch
// settlement specification: a declaration waits for an idle signer, so only a result that shows
// that the kind has no work leaves the turn open. Each error type and each error variable of this
// package must have a row, so that a new kind of planning error fails this test until it gets
// its row.
func TestSentryPlanConclusiveFollowsTheModelIdleRule(t *testing.T) {
	kinds := []actionKind{joinTournament, recoverBond, acceptTournament, stageTournament, defendDispute}
	settlement := []actionKind{acceptTournament, stageTournament}
	readFailure := errors.New("read failed")
	refused := &model.DeploymentRefusal{Conclusive: true, Cause: "the deployment is refused"}
	waiting := &model.DeploymentRefusal{Cause: "deployment verification is unavailable"}
	rows := []struct {
		name string
		call bool
		err  error
		open []actionKind
	}{
		// The model: a new stage or accept that the node can send closes the turn. Each other
		// kind of work that the node can send closes it too.
		{name: "a call", call: true},
		// The model: a wait on the field, also after a failed read. The planner gives no
		// call and no error for it, as for a kind with no work.
		{name: "no call and no error", open: kinds},
		// The model: a foreclosure at the action block that the database lacks.
		{name: "actionBlockForeclosure", err: &actionBlockForeclosure{}, open: settlement},
		// The model: a stored foreclosure. The planner gives ErrIneligible for it.
		{name: "ineligible", err: txsender.ErrIneligible, open: kinds},
		// The model: a conclusively different winner leaves the turn open. Only the control
		// mut_loss_poisons_idle.cfg closes it.
		{name: "differentRootWinner", err: &differentRootWinner{err: errors.New("the root winner has another final state")},
			open: []actionKind{joinTournament, acceptTournament, stageTournament}},
		// Not modeled. A root join at a foreclosure that the database lacks closes the turn,
		// and so does each other protocol wait.
		{name: "errProtocolWait", err: errProtocolWait},
		// Not modeled. Each of these results shows that the kind has no work.
		{name: "errDisputeInactive", err: errDisputeInactive, open: kinds},
		{name: "a conclusive deployment refusal", err: refused, open: kinds},
		{name: "consensusRefusal", err: &consensusRefusal{reason: refused}, open: kinds},
		{name: "joinRefusal", err: &joinRefusal{cause: refused}, open: kinds},
		{name: "a join refusal with a deadline", err: &joinRefusal{deadline: 150}, open: kinds},
		{name: "a refusal in each part", err: errors.Join(txsender.ErrIneligible, refused), open: kinds},
		// Not modeled. A new seal that the node has not stored gives the defense no work yet.
		{name: "disputeSealUnobserved", err: &disputeSealUnobserved{}, open: []actionKind{defendDispute}},
		// Not modeled. Each of these results can hide work that the node can send later.
		{name: "a join refusal with an invalid clock", err: &joinRefusal{}},
		{name: "a deployment wait", err: waiting},
		{name: "a failed read", err: readFailure},
		{name: "a failed read in one part", err: errors.Join(txsender.ErrIneligible, readFailure)},
		{name: "an inconclusive read", err: txsender.ErrInconclusive},
		{name: "rootJoinReadTimeout", err: &rootJoinReadTimeout{cause: context.DeadlineExceeded}},
		{name: "disputeEvidenceError", err: &disputeEvidenceError{cause: readFailure}},
		{name: "epochAdmissionWait", err: &epochAdmissionWait{writer: storePRTChosenResultWriter}},
		{name: "childWriteFailure", err: &childWriteFailure{cause: readFailure}},
		{name: "childSplicePositionError", err: &childSplicePositionError{reason: "epoch padding"}},
		{name: "childPeriodRootError", err: &childPeriodRootError{}},
		{name: "stepPublicationError", err: &stepPublicationError{cause: readFailure}},
		{name: "childChainCheckError", err: &childChainCheckError{phase: childCheckPhaseInitial, cause: readFailure}},
		{name: "a childChainCheckError with no cause", err: &childChainCheckError{phase: childCheckPhaseInitial}},
		{name: "errDisputeReadLimit", err: errDisputeReadLimit},
		{name: "errDeploymentVerificationWait", err: errDeploymentVerificationWait},
		{name: "errApplicationLinkWait", err: errApplicationLinkWait},
		{name: "errDisputeReplayRequired", err: errDisputeReplayRequired},
		{name: "errDisputeDataUnavailable", err: errDisputeDataUnavailable},
		{name: "errChildCollectionRPCTimeout", err: errChildCollectionRPCTimeout},
		{name: "errInvalidBondRecovery", err: errInvalidBondRecovery},
		{name: "errTournamentMatchPhaseChanged", err: errTournamentMatchPhaseChanged},
		{name: "errUnpinnedTournamentRead", err: errUnpinnedTournamentRead},
		{name: "errForeclosureUnlocated", err: errForeclosureUnlocated},
	}

	t.Run("new plan", func(t *testing.T) {
		app := &model.Application{ID: 8, IApplicationAddress: common.HexToAddress("0xb100")}
		for _, row := range rows {
			for _, kind := range kinds {
				inventory := newSentryInventory(txsender.BlockRef{}, txsender.BlockRef{}, false)
				entry := &sentryAppInventory{}
				inventory.byApp[deploymentIdentity(app)] = entry
				var call *plannedAction
				if row.call {
					call = &plannedAction{Key: actionID{Kind: kind}}
				}
				inventory.result(app, kind, call, row.err)
				require.Equal(t, slices.Contains(row.open, kind), entry.blocker == nil,
					"%s for a new %s: true means an open turn", row.name, actionName(kind))
			}
		}
	})

	t.Run("each error of the package has a row", func(t *testing.T) {
		// A row covers the type of its error, or the error variable that its name gives.
		pkgPath := reflect.TypeFor[actionBlockForeclosure]().PkgPath()
		covered := make(map[string]bool)
		for _, row := range rows {
			covered[row.name] = true
			if typ := reflect.TypeOf(row.err); typ != nil {
				if typ.Kind() == reflect.Pointer {
					typ = typ.Elem()
				}
				if typ.PkgPath() == pkgPath {
					covered[typ.Name()] = true
				}
			}
		}
		for _, name := range declaredErrors(t) {
			require.True(t, covered[name], "%s has no row: give its effect on the optional sentry turn", name)
		}
	})

	t.Run("sent action", func(t *testing.T) {
		// The model: a held vote closes the turn of the other applications. Not modeled: a sent
		// stage or accept that waits also closes it, by the accepted limit of 2026-12-04. Next
		// asks for the optional turn only when no action or a held vote is current.
		for _, kind := range []actionKind{sentryClaim, acceptTournament, stageTournament} {
			t.Run(actionName(kind), func(t *testing.T) {
				f, _ := newSentryFixture(t)
				sibling, epoch := addSentryVotingSibling(t, f)
				var sent actionID
				if kind == sentryClaim {
					vote, err := f.d.planSentryDeclaration(t.Context(), sibling, f.block, f.chainRef(100), nil)
					require.NoError(t, err)
					require.NotNil(t, vote.call, vote.reason)
					sent = vote.call.Key
				} else {
					dave := f.d.adapterFactory.(sentryFixtureFactory).dave[sibling.IConsensusAddress]
					dave.view = resultTestSnapshot(epoch, kind == acceptTournament)
					dave.view.accept.IsClaimStagingPeriodOver = true
					call, err := f.d.planAction(t.Context(), sibling, kind, f.block, f.chainRef(100))
					require.NoError(t, err)
					require.NotNil(t, call)
					sent = call.Key
					f.d.heldAction, f.d.heldPolicy = sent, f.chainRef(100)
					// The sent action waits on its field.
					f.backend.validators = map[common.Address]common.Address{sibling.IApplicationAddress: otherOutputsValidator}
				}
				next := func(current *txsender.Current[actionID]) (txsender.Decision[actionID], *plannedAction) {
					pass := &deliveryPass{delivery: f.d}
					decision, err := pass.nextForTest(t.Context(), f.block, current)
					require.NoError(t, err)
					return decision, pass.selected
				}
				_, control := next(nil)
				require.NotNil(t, control, "with no current action the turn is open")
				require.Equal(t, f.app.ID, control.Key.ApplicationID)
				require.Equal(t, sentryClaim, control.Key.Kind)
				decision, held := next(&txsender.Current[actionID]{Action: sent})
				require.False(t, held != nil && held.Key.ApplicationID == f.app.ID, "the sent action closes the turn")
				if kind != sentryClaim {
					// A change of the field neither cancels nor replaces a stage or an accept that the node sent.
					require.Nil(t, held)
					require.Equal(t, txsender.Wait[actionID]("current PRT action waits for its protocol window"), decision)
				}
			})
		}
	})
}

// declaredErrors gives the name of each error type (a type with an Error method) and each
// package variable whose name starts with err in the source files of this package.
func declaredErrors(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	var names []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if decl.Recv == nil || decl.Name.Name != "Error" {
					continue
				}
				receiver := decl.Recv.List[0].Type
				if pointer, ok := receiver.(*ast.StarExpr); ok {
					receiver = pointer.X
				}
				// The receiver of a generic type gives its type parameters in an index expression.
				switch generic := receiver.(type) {
				case *ast.IndexExpr:
					receiver = generic.X
				case *ast.IndexListExpr:
					receiver = generic.X
				}
				names = append(names, receiver.(*ast.Ident).Name)
			case *ast.GenDecl:
				if decl.Tok != token.VAR {
					continue
				}
				for _, spec := range decl.Specs {
					for _, ident := range spec.(*ast.ValueSpec).Names {
						if strings.HasPrefix(ident.Name, "err") {
							names = append(names, ident.Name)
						}
					}
				}
			}
		}
	}
	require.NotEmpty(t, names)
	return names
}
