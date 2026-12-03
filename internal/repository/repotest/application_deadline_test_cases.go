// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repotest

import (
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
)

func (s *ApplicationSuite) TestCreateApplicationAdvanceDeadlines() {
	const (
		legacyIncrement   = 10 * time.Second
		prtIncrement      = 60 * time.Second
		explicitIncrement = 7 * time.Second
		explicitMaximum   = 25 * time.Hour
	)

	cases := []struct {
		name      string
		consensus model.Consensus
		explicit  bool
		increment time.Duration
		maximum   time.Duration
	}{
		{"authority_default", model.Consensus_Authority, false, legacyIncrement, 0},
		{"quorum_default", model.Consensus_Quorum, false, legacyIncrement, 0},
		{"prt_default", model.Consensus_PRT, false, prtIncrement, 0},
		{"authority_explicit", model.Consensus_Authority, true, explicitIncrement, explicitMaximum},
		{"quorum_explicit", model.Consensus_Quorum, true, explicitIncrement, explicitMaximum},
		{"prt_explicit", model.Consensus_PRT, true, explicitIncrement, explicitMaximum},
		{"prt_explicit_zero", model.Consensus_PRT, true, explicitIncrement, 0},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			builder := NewApplicationBuilder().WithConsensus(tc.consensus)
			if tc.explicit {
				builder.WithExecutionParameters(model.ExecutionParameters{
					SnapshotGapInputs:     model.PrtDefaultSnapshotGapInputs,
					AdvanceIncCycles:      1,
					AdvanceMaxCycles:      1,
					InspectIncCycles:      1,
					InspectMaxCycles:      1,
					AdvanceIncDeadline:    explicitIncrement,
					AdvanceMaxDeadline:    tc.maximum,
					InspectIncDeadline:    time.Second,
					InspectMaxDeadline:    time.Second,
					LoadDeadline:          time.Second,
					StoreDeadline:         time.Second,
					FastDeadline:          time.Second,
					MaxConcurrentInspects: 1,
				})
			}
			app := builder.Create(s.Ctx, s.T(), s.Repo)
			s.checkAdvanceDeadlines(app, tc.increment, tc.maximum)
		})
	}
}

func (s *ApplicationSuite) TestUpdateApplicationAdvanceMaximumDeadline() {
	s.Run("positive then zero", func() {
		app := NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(s.Ctx, s.T(), s.Repo)
		params, err := s.Repo.GetExecutionParameters(s.Ctx, app.ID)
		s.Require().NoError(err)
		s.Require().NotNil(params)

		for _, deadline := range []time.Duration{25 * time.Hour, 0} {
			params.AdvanceMaxDeadline = deadline
			s.Require().NoError(s.Repo.UpdateExecutionParameters(s.Ctx, params))
			s.checkAdvanceDeadlines(app, model.PrtAdvanceIncDeadline, deadline)
		}
	})
}

func (s *ApplicationSuite) checkAdvanceDeadlines(app *model.Application, increment, maximum time.Duration) {
	s.T().Helper()
	params, err := s.Repo.GetExecutionParameters(s.Ctx, app.ID)
	s.Require().NoError(err)
	s.Require().NotNil(params)
	s.Equal(increment, params.AdvanceIncDeadline)
	s.Equal(maximum, params.AdvanceMaxDeadline)

	registered, err := s.Repo.GetApplication(s.Ctx, app.Name)
	s.Require().NoError(err)
	s.Require().NotNil(registered)
	s.Equal(increment, registered.ExecutionParameters.AdvanceIncDeadline)
	s.Equal(maximum, registered.ExecutionParameters.AdvanceMaxDeadline)

	apps, _, err := s.Repo.ListApplications(s.Ctx,
		repository.ApplicationFilter{AfterID: new(app.ID - 1), ThroughID: &app.ID},
		repository.Pagination{Limit: 1}, false)
	s.Require().NoError(err)
	s.Require().Len(apps, 1)
	s.Require().Equal(app.ID, apps[0].ID)
	s.Equal(increment, apps[0].ExecutionParameters.AdvanceIncDeadline)
	s.Equal(maximum, apps[0].ExecutionParameters.AdvanceMaxDeadline)
}
